package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func dshProfileViewForConfig(cfg Config) HarnessDSHProfileView {
	profile := inspectDSHProfile(cfg, nil)
	bundle := resolveDSHProfileBundle(cfg)
	return HarnessDSHProfileView{
		State:           profile.State,
		OK:              profile.OK(),
		Reason:          profile.Reason,
		Detail:          dshProfileGuidance(cfg, profile),
		BundleAvailable: bundle.Path != "",
		BundleDisabled:  bundle.Configured && strings.TrimSpace(bundle.Path) == "",
		BundleSource:    bundle.Source,
		BundlePath:      bundle.Path,
		BundleDisplay:   harnessDisplayPath(bundle.Path, cfg.Home),
	}
}

// saveDSHBundleUpload validates and atomically stores an uploaded tgz at the
// effective local bundle path (explicit env path when configured, otherwise the
// stable standalone data-dir copy). Validation happens before replacing any
// existing bundle so a bad upload cannot break a working profile.
func saveDSHBundleUpload(cfg Config, src io.Reader) (string, error) {
	cfg = cfg.withDefaults()
	if bundle, explicit := dshProfileBundleEnvValue(cfg); explicit && strings.TrimSpace(bundle) == "" {
		return "", fmt.Errorf("%s 已显式置空，已禁用 DSH bundle 上传与自动初始化；请移除该空值配置或设置为 .tgz 路径后重启 Web", harnessDSHProfileBundleEnv)
	}
	dest := dshProfileBundleUploadDestination(cfg)
	if dest == "" {
		return "", errors.New("无法确定 DSH bundle 保存路径")
	}
	dir := filepath.Dir(dest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建 bundle 目录失败：%v", err)
	}
	tmp, err := os.CreateTemp(dir, ".dsh-runtime.tmp-*")
	if err != nil {
		return "", fmt.Errorf("创建 bundle 临时文件失败：%v", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	written, copyErr := io.Copy(tmp, io.LimitReader(src, harnessDSHProfileBundleMaxBytes+1))
	closeErr := tmp.Close()
	if copyErr != nil {
		cleanup()
		return "", fmt.Errorf("读取上传文件失败：%v", copyErr)
	}
	if closeErr != nil {
		cleanup()
		return "", fmt.Errorf("写入上传文件失败：%v", closeErr)
	}
	if written > harnessDSHProfileBundleMaxBytes {
		_ = os.Remove(tmpName)
		return "", errDSHBundleTooLarge
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		cleanup()
		return "", fmt.Errorf("设置 bundle 权限失败：%v", err)
	}
	raw, err := readDSHBundleManifest(tmpName)
	if err != nil {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("DSH runtime bundle 无效：%v", err)
	}
	manifest, ok := parseDSHPluginManifest(raw, "", "bundle")
	if !ok {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("DSH runtime bundle 无效：package/package.json 无法解析")
	}
	if manifest.Name != harnessDSHPluginPackage {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("DSH runtime bundle 无效：包名是 %s，需要 %s", manifest.Name, harnessDSHPluginPackage)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		cleanup()
		return "", fmt.Errorf("保存 DSH runtime bundle 失败：%v", err)
	}
	return dest, nil
}

var errDSHBundleTooLarge = errors.New("DSH runtime bundle 超过大小上限")

func (s *Server) handleHarnessDSHBundleUpload(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	if s.runtime == nil {
		writeJSONError(w, http.StatusConflict, "运行状态不可用")
		return
	}
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeJSONError(w, http.StatusConflict, blocked.Reason)
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "另一个操作正在进行，请稍后重试。")
		return
	}
	defer release()
	s.runtime.magpieRenderMu.Lock()
	defer s.runtime.magpieRenderMu.Unlock()

	r.Body = http.MaxBytesReader(w, r.Body, harnessDSHProfileBundleMaxBytes+(1<<20))
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) || strings.Contains(err.Error(), "request body too large") {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "上传文件过大（上限 128 MB）")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "上传请求格式错误，请选择 .tgz 文件")
		return
	}
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	file, header, err := r.FormFile("bundle")
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "请选择 DSH runtime bundle .tgz 文件")
		return
	}
	defer file.Close()
	if header != nil && header.Size > harnessDSHProfileBundleMaxBytes {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "上传文件过大（上限 128 MB）")
		return
	}
	cfg := s.cfg.withDefaults()
	savedPath, err := saveDSHBundleUpload(cfg, file)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errDSHBundleTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSONError(w, status, redactHarnessError(err.Error()))
		return
	}

	message := "已保存 DSH runtime bundle。"
	installed := false
	var initErr error
	dshBin := harnessLinkPath(cfg, "dsh")
	if harnessExecutableFile(dshBin) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		installed, initErr = ensureDSHProfileReady(ctx, cfg, dshBin, nil)
		cancel()
	} else {
		message = "已保存 DSH runtime bundle；安装 DSH 后会用它自动初始化 multica profile。"
	}
	profile := dshProfileViewForConfig(cfg)
	s.invalidateHarnessProbeCache()
	payload := map[string]any{
		"ok":        true,
		"saved":     true,
		"installed": installed,
		"path":      savedPath,
		"display":   harnessDisplayPath(savedPath, cfg.Home),
		"profile":   profile,
	}
	if initErr != nil {
		initErr = errors.New(redactHarnessError(initErr.Error()))
		payload["init_error"] = initErr.Error()
		payload["message"] = "bundle 已保存，但初始化 DSH profile 失败：" + initErr.Error()
	} else if installed {
		payload["message"] = "已保存 DSH runtime bundle 并初始化 DSH profile（multica）。"
	} else if profile.OK {
		payload["message"] = "已保存 DSH runtime bundle；DSH profile（multica）已就绪。"
	} else {
		payload["message"] = message
	}
	writeJSON(w, http.StatusOK, payload)
}
