package web

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	harnessActionInstall        = "install"
	harnessActionUpgrade        = "upgrade"
	harnessActionSwitch         = "switch"
	harnessActionRollback       = "rollback"
	harnessActionRestoreInitial = "restore_initial"

	harnessStepPending = "pending"
	harnessStepRunning = "running"
	harnessStepOK      = "ok"
	harnessStepFailed  = "failed"

	harnessMaxPackageBytes = 512 << 20
)

var harnessVersionPattern = regexp.MustCompile(`^[0-9][0-9A-Za-z.+_-]*$`)

type harnessNPMDist struct {
	Tarball   string `json:"tarball"`
	Integrity string `json:"integrity"`
	Shasum    string `json:"shasum"`
}

type harnessNPMVersion struct {
	Version string         `json:"version"`
	Dist    harnessNPMDist `json:"dist"`
}

type harnessNPMMetadata struct {
	Name     string                       `json:"name"`
	DistTags map[string]string            `json:"dist-tags"`
	Versions map[string]harnessNPMVersion `json:"versions"`
}

// Test seams. Production uses the npm CLI and the shared HTTP client.
var harnessInstallPackage = defaultHarnessInstallPackage
var harnessDownloadTarball = defaultHarnessDownloadTarball

type HarnessVersionStep struct {
	Key    string `json:"key"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

type HarnessVersionResult struct {
	OK              bool                 `json:"ok"`
	Tool            string               `json:"tool"`
	Version         string               `json:"version,omitempty"`
	PreviousVersion string               `json:"previous_version,omitempty"`
	Source          string               `json:"source,omitempty"`
	Steps           []HarnessVersionStep `json:"steps"`
	Error           string               `json:"error,omitempty"`
}

type HarnessVersionList struct {
	Tool            string                    `json:"tool"`
	Package         string                    `json:"package"`
	CurrentVersion  string                    `json:"current_version,omitempty"`
	LatestVersion   string                    `json:"latest_version,omitempty"`
	PreviousVersion string                    `json:"previous_version,omitempty"`
	InitialVersion  string                    `json:"initial_version,omitempty"`
	IncludePre      bool                      `json:"include_prerelease"`
	Query           string                    `json:"query,omitempty"`
	Compatibility   *HarnessCompatibilityView `json:"compatibility,omitempty"`
	Versions        []HarnessVersionView      `json:"versions"`
}

func (cfg Config) harnessRegistryURL(pkg string) string {
	registry := strings.TrimRight(strings.TrimSpace(cfg.HarnessRegistry), "/")
	if registry == "" {
		registry = DefaultHarnessRegistry
	}
	return registry + "/" + strings.Replace(pkg, "/", "%2F", 1)
}

func fetchHarnessNPMMetadata(ctx context.Context, cfg Config, pkg string) (*harnessNPMMetadata, error) {
	cfg = cfg.withDefaults()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.harnessRegistryURL(pkg), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := cfg.HarnessHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("npm registry 返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var meta harnessNPMMetadata
	if err := json.Unmarshal(body, &meta); err != nil {
		return nil, fmt.Errorf("npm registry 返回无法解析的数据：%w", err)
	}
	if len(meta.Versions) == 0 {
		return nil, errors.New("npm registry 没有返回可用版本")
	}
	return &meta, nil
}

func semverParts(version string) (core [3]int, pre string, ok bool) {
	v := normalizeHarnessVersion(version)
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		pre = v[idx+1:]
		v = v[:idx]
	}
	segments := strings.Split(v, ".")
	if len(segments) < 1 || len(segments) > 3 {
		return core, pre, false
	}
	for i := 0; i < 3; i++ {
		if i >= len(segments) {
			core[i] = 0
			continue
		}
		n, err := strconv.Atoi(segments[i])
		if err != nil || n < 0 {
			return core, pre, false
		}
		core[i] = n
	}
	return core, pre, true
}

func compareHarnessVersions(left, right string) int {
	lc, lp, lok := semverParts(left)
	rc, rp, rok := semverParts(right)
	if lok && rok {
		for i := 0; i < 3; i++ {
			if lc[i] != rc[i] {
				if lc[i] < rc[i] {
					return -1
				}
				return 1
			}
		}
		if lp == rp {
			return 0
		}
		if lp == "" {
			return 1
		}
		if rp == "" {
			return -1
		}
		if lp < rp {
			return -1
		}
		return 1
	}
	return strings.Compare(normalizeHarnessVersion(left), normalizeHarnessVersion(right))
}

func isPrereleaseVersion(version string) bool {
	return strings.Contains(normalizeHarnessVersion(version), "-")
}

func sortHarnessVersionsDesc(versions []string) []string {
	sorted := append([]string(nil), versions...)
	sort.SliceStable(sorted, func(i, j int) bool {
		return compareHarnessVersions(sorted[i], sorted[j]) > 0
	})
	return sorted
}

func harnessVersionOptions(selection harnessSelection, tool string, versions []string, compatibility *HarnessCompatibilityView) []HarnessVersionView {
	current := selection.Current[tool]
	previous := selection.Previous[tool]
	initial := selection.Initial[tool]
	latest := ""
	for _, version := range versions {
		if !isPrereleaseVersion(version) {
			latest = version
			break
		}
	}
	requirement := ""
	if tool == "dsh" && compatibility != nil {
		requirement = strings.TrimSpace(compatibility.Requirement)
	}
	out := make([]HarnessVersionView, 0, len(versions))
	for _, version := range versions {
		item := HarnessVersionView{
			Version:   version,
			Latest:    version == latest,
			Current:   version == current,
			Previous:  version == previous,
			Available: version == current || version == previous || version == initial,
			Initial:   version == initial,
		}
		if requirement != "" {
			compatible := satisfiesHarnessSemverRange(version, requirement)
			item.Compatible = &compatible
			if !compatible {
				item.CompatibilityNote = "与当前 Multica DSH 插件不兼容（要求 " + requirement + "）"
			}
		}
		out = append(out, item)
	}
	return out
}

// listHarnessVersions queries the registry and returns a filtered/sorted list.
func listHarnessVersions(ctx context.Context, cfg Config, tool HarnessTool, includePre bool, query string) (HarnessVersionList, error) {
	selection, err := readHarnessSelection(cfg)
	if err != nil {
		selection = emptyHarnessSelection()
	}
	var compatibility *HarnessCompatibilityView
	if tool.ID == "dsh" {
		compatibility = dshCompatibilityFor(cfg, selection.Current[tool.ID])
	}
	result := HarnessVersionList{
		Tool:            tool.ID,
		Package:         tool.Package,
		CurrentVersion:  selection.Current[tool.ID],
		LatestVersion:   "",
		PreviousVersion: selection.Previous[tool.ID],
		InitialVersion:  selection.Initial[tool.ID],
		IncludePre:      includePre,
		Query:           query,
		Compatibility:   compatibility,
		Versions:        []HarnessVersionView{},
	}
	meta, err := fetchHarnessNPMMetadata(ctx, cfg, tool.Package)
	if err != nil {
		// Offline fallback: expose locally known versions only.
		result.Versions = harnessVersionOptions(selection, tool.ID, []string{}, compatibility)
		return result, err
	}
	names := make([]string, 0, len(meta.Versions))
	for name := range meta.Versions {
		if !includePre && isPrereleaseVersion(name) {
			continue
		}
		if query != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(query)) {
			continue
		}
		names = append(names, name)
	}
	names = sortHarnessVersionsDesc(names)
	if latest := normalizeHarnessVersion(meta.DistTags["latest"]); latest != "" {
		result.LatestVersion = latest
	} else if len(names) > 0 {
		for _, name := range names {
			if !isPrereleaseVersion(name) {
				result.LatestVersion = name
				break
			}
		}
	}
	result.Versions = harnessVersionOptions(selection, tool.ID, names, compatibility)
	return result, nil
}

// latestHarnessVersion returns the dist-tag latest (or newest stable version).
func latestHarnessVersion(ctx context.Context, cfg Config, tool HarnessTool) (string, error) {
	meta, err := fetchHarnessNPMMetadata(ctx, cfg, tool.Package)
	if err != nil {
		return "", err
	}
	if latest := normalizeHarnessVersion(meta.DistTags["latest"]); latest != "" {
		return latest, nil
	}
	names := make([]string, 0, len(meta.Versions))
	for name := range meta.Versions {
		if !isPrereleaseVersion(name) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		for name := range meta.Versions {
			names = append(names, name)
		}
	}
	sorted := sortHarnessVersionsDesc(names)
	if len(sorted) == 0 {
		return "", errors.New("npm registry 没有可用版本")
	}
	return sorted[0], nil
}

func verifyHarnessTarball(path, integrity, shasum string) error {
	integrity = strings.TrimSpace(integrity)
	shasum = strings.ToLower(strings.TrimSpace(shasum))
	if integrity == "" && shasum == "" {
		return errors.New("npm 元数据缺少完整性摘要")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if integrity != "" {
		parts := strings.SplitN(integrity, "-", 2)
		if len(parts) == 2 {
			var hash []byte
			expected, _ := base64.StdEncoding.DecodeString(parts[1])
			switch parts[0] {
			case "sha512":
				h := sha512.New()
				if _, err := io.Copy(h, file); err != nil {
					return err
				}
				hash = h.Sum(nil)
			case "sha256":
				h := sha256.New()
				if _, err := io.Copy(h, file); err != nil {
					return err
				}
				hash = h.Sum(nil)
			case "sha1":
				h := sha1.New()
				if _, err := io.Copy(h, file); err != nil {
					return err
				}
				hash = h.Sum(nil)
			}
			if len(hash) > 0 {
				if len(expected) > 0 {
					if len(hash) != len(expected) {
						return errors.New("安装包完整性校验失败")
					}
					for i := range hash {
						if hash[i] != expected[i] {
							return errors.New("安装包完整性校验失败")
						}
					}
					return nil
				}
				// Some registries mirror sha512 as hex; accept that too.
				expectedHex := strings.ToLower(parts[1])
				if hex.EncodeToString(hash) == expectedHex {
					return nil
				}
				return errors.New("安装包完整性校验失败")
			}
		}
		if strings.HasPrefix(integrity, "sha512-") || strings.HasPrefix(integrity, "sha256-") {
			return errors.New("安装包完整性摘要格式无效")
		}
	}
	if shasum != "" {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		h := sha1.New()
		if _, err := io.Copy(h, file); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != shasum {
			return errors.New("安装包完整性校验失败")
		}
		return nil
	}
	return nil
}

func harnessTempRoot(cfg Config) (string, error) {
	dir := filepath.Join(harnessRoot(cfg), "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// downloadHarnessTarball fetches the tarball into a temp file and verifies
// integrity before returning its path. The caller removes the returned dir.
func defaultHarnessDownloadTarball(ctx context.Context, cfg Config, meta *harnessNPMVersion) (string, string, error) {
	tarballURL := strings.TrimSpace(meta.Dist.Tarball)
	if tarballURL == "" {
		return "", "", errors.New("npm 元数据缺少安装包地址")
	}
	parsed, err := url.Parse(tarballURL)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", "", errors.New("npm 安装包地址无效")
	}
	tempRoot, err := harnessTempRoot(cfg)
	if err != nil {
		return "", "", err
	}
	dir, err := os.MkdirTemp(tempRoot, "pkg-*")
	if err != nil {
		return "", "", err
	}
	name := "package.tgz"
	path := filepath.Join(dir, name)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tarballURL, nil)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	resp, err := cfg.HTTPClientForHarness().Do(req)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_ = os.RemoveAll(dir)
		return "", "", fmt.Errorf("下载安装包失败：HTTP %d", resp.StatusCode)
	}
	out, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	written, copyErr := io.Copy(out, io.LimitReader(resp.Body, harnessMaxPackageBytes+1))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || written > harnessMaxPackageBytes {
		_ = os.RemoveAll(dir)
		if written > harnessMaxPackageBytes {
			return "", "", errors.New("安装包体积超出限制")
		}
		if copyErr != nil {
			return "", "", copyErr
		}
		return "", "", closeErr
	}
	if err := verifyHarnessTarball(path, meta.Dist.Integrity, meta.Dist.Shasum); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	return path, dir, nil
}

func (cfg Config) HTTPClientForHarness() *http.Client {
	if cfg.HarnessHTTPClient != nil {
		return cfg.HarnessHTTPClient
	}
	return &http.Client{Timeout: DefaultHarnessTimeout}
}

// defaultHarnessInstallPackage installs the verified tarball into a staging
// global prefix with npm. npm verifies dependency integrity as well; the main
// package integrity was already checked before this call.
func defaultHarnessInstallPackage(ctx context.Context, cfg Config, tool, version, tarballPath, stageDir string) error {
	cfg = cfg.withDefaults()
	bin, err := ensureHarnessDependency(ctx, cfg, nil, "npm")
	if err != nil {
		return fmt.Errorf("%s（版本安装需要可用的 npm）", redactHarnessError(err.Error()))
	}
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		return err
	}
	args := []string{
		"install", "--global", "--prefix", stageDir,
		"--no-audit", "--no-fund", "--loglevel=error",
		"--registry", strings.TrimRight(cfg.HarnessRegistry, "/"),
		tarballPath,
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(harnessDependencyEnvironment(cfg, nil),
		"npm_config_registry="+strings.TrimRight(cfg.HarnessRegistry, "/"),
		"npm_config_update_notifier=false",
	)
	output, err := cmd.CombinedOutput()
	if err != nil {
		detail := redactHarnessError(strings.TrimSpace(string(output)))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("npm 安装失败：%s", detail)
	}
	return nil
}

func sanitizeHarnessError(raw string) string {
	text := strings.TrimSpace(raw)
	text = regexp.MustCompile(`sk-[A-Za-z0-9_-]{6,}`).ReplaceAllString(text, "sk-***")
	text = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)(bearer\s+)?[^\s"']+`).ReplaceAllString(text, "${1}***")
	text = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/-]+=*`).ReplaceAllString(text, "${1}***")
	text = regexp.MustCompile(`://([^/@\s]+)@`).ReplaceAllString(text, "://***@")
	text = regexp.MustCompile(`(?i)((?:token|password|api[_-]?key)\s*[:=]\s*)[^\s"']+`).ReplaceAllString(text, "${1}***")
	text = strings.ReplaceAll(text, "\r", " ")
	return strings.Join(strings.Fields(text), " ")
}

func redactHarnessError(raw string) string {
	text := sanitizeHarnessError(raw)
	if len(text) > 800 {
		cut := 800
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut] + "…"
	}
	return text
}

func initialHarnessBin(cfg Config, tool string) string {
	return filepath.Join(cfg.HarnessImageDir, "bin", tool)
}

// installInitialHarnessVersion seeds a version dir that links to the image's
// immutable initial prefix, making the initial version restorable offline.
func installInitialHarnessVersion(cfg Config, tool, version string) error {
	imageBin := initialHarnessBin(cfg, tool)
	info, err := os.Stat(imageBin)
	if err != nil || info.IsDir() {
		return errors.New("镜像初始版本不可用")
	}
	versionDir := harnessVersionDir(cfg, tool, version)
	binPath := filepath.Join(versionDir, "bin", tool)
	if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
		return err
	}
	_ = os.Remove(binPath)
	abs, err := filepath.Abs(imageBin)
	if err != nil {
		abs = imageBin
	}
	if err := os.Symlink(abs, binPath); err != nil {
		return err
	}
	return os.WriteFile(harnessVersionMarker(versionDir), []byte(version+"\n"), 0o644)
}

func harnessVersionInstalled(cfg Config, tool, version string) bool {
	versionDir := harnessVersionDir(cfg, tool, version)
	if got := detectHarnessVersion(cfg, tool, versionDir); got == version {
		return true
	}
	binPath := harnessToolBin(cfg, tool, version)
	info, err := os.Stat(binPath)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func harnessToolStepName(key string) string {
	switch key {
	case "prepare":
		return "准备"
	case "verify":
		return "校验"
	case "switch":
		return "切换"
	case "entry":
		return "核对任务入口"
	default:
		return key
	}
}

func newHarnessSteps() []HarnessVersionStep {
	keys := []string{"prepare", "verify", "switch", "entry"}
	steps := make([]HarnessVersionStep, 0, len(keys))
	for _, key := range keys {
		steps = append(steps, HarnessVersionStep{Key: key, Name: harnessToolStepName(key), Status: harnessStepPending})
	}
	return steps
}

func setHarnessStep(steps []HarnessVersionStep, key, status, detail string) {
	for i := range steps {
		if steps[i].Key == key {
			steps[i].Status = status
			steps[i].Detail = detail
			return
		}
	}
}

// applyHarnessVersion installs/switches/rolls back one tool atomically. The
// caller must hold the runtime write lock (opMu + magpieRenderMu), which makes
// version changes mutually exclusive with configuration sync writes.
func applyHarnessVersion(ctx context.Context, cfg Config, tool HarnessTool, action, requestedVersion string) HarnessVersionResult {
	cfg = cfg.withDefaults()
	toolID := tool.ID
	result := HarnessVersionResult{Tool: tool.ID, Steps: newHarnessSteps()}
	fail := func(step, detail string) HarnessVersionResult {
		result.OK = false
		result.Error = redactHarnessError(detail)
		setHarnessStep(result.Steps, step, harnessStepFailed, result.Error)
		return result
	}

	// Step 1: prepare — initialize layout and resolve target version.
	selection, err := ensureHarnessInitialized(cfg)
	if err != nil {
		return fail("prepare", "初始化 Harness 目录失败："+err.Error())
	}
	previous := selection.Current[tool.ID]
	result.PreviousVersion = previous
	target := normalizeHarnessVersion(requestedVersion)
	upgradeToLatest := false
	switch action {
	case harnessActionUpgrade:
		if target == "" {
			setHarnessStep(result.Steps, "prepare", harnessStepRunning, "正在查询最新版本…")
			latest, fetchErr := latestHarnessVersion(ctx, cfg, tool)
			if fetchErr != nil {
				return fail("prepare", "查询最新版本失败："+fetchErr.Error())
			}
			target = latest
			upgradeToLatest = true
		}
	case harnessActionRollback:
		target = selection.Previous[tool.ID]
		if target == "" {
			return fail("prepare", "没有可回退的上一版本")
		}
	case harnessActionRestoreInitial:
		target = selection.Initial[tool.ID]
		if target == "" {
			return fail("prepare", "没有可用的镜像初始版本")
		}
	case harnessActionSwitch, harnessActionInstall:
		if target == "" {
			return fail("prepare", "未指定版本")
		}
	default:
		return fail("prepare", "不支持的版本操作")
	}
	if !harnessVersionPattern.MatchString(target) || len(target) > 80 {
		return fail("prepare", "版本格式无效")
	}
	result.Version = target
	if target == previous && action != harnessActionUpgrade && action != harnessActionRestoreInitial && action != harnessActionRollback {
		setHarnessStep(result.Steps, "prepare", harnessStepOK, "目标版本已是当前版本")
		if tool.ID == "dsh" {
			setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在执行 DSH profile 兼容性探测…")
			detail, profileErr := verifyHarnessDSHProfileForTarget(cfg, tool, target, harnessToolBin(cfg, toolID, target))
			if profileErr != nil {
				return fail("verify", profileErr.Error()+"；已保留当前版本 "+target)
			}
			setHarnessStep(result.Steps, "verify", harnessStepOK, detail)
		} else {
			setHarnessStep(result.Steps, "verify", harnessStepOK, "版本已存在，无需下载")
		}
		setHarnessStep(result.Steps, "switch", harnessStepOK, "当前版本保持不变")
		entryErr := verifyHarnessTaskEntry(cfg, tool, target)
		if entryErr != nil {
			return fail("entry", entryErr.Error())
		}
		setHarnessStep(result.Steps, "entry", harnessStepOK, harnessTaskEntryReadyDetail(target))
		result.Source = "local"
		result.OK = true
		return result
	}

	// Determine whether the target is already installed locally. Restoring the
	// image initial version always reseeds from the immutable image prefix so
	// it works offline even if the local copy was damaged or removed.
	alreadyInstalled := harnessVersionInstalled(cfg, toolID, target)
	offlineInitial := target == selection.Initial[tool.ID] && fileExists(initialHarnessBin(cfg, toolID)) &&
		(action == harnessActionRestoreInitial || !alreadyInstalled)
	source := "registry"
	if offlineInitial {
		source = "initial"
	} else if alreadyInstalled {
		source = "local"
	}
	result.Source = source
	setHarnessStep(result.Steps, "prepare", harnessStepOK, "目标版本 "+target)
	if upgradeToLatest {
		result.Steps[0].Detail += "（最新版本）"
	}

	// Step 2: verify/install into a staging directory.
	versionExistedBefore := harnessVersionInstalled(cfg, toolID, target)
	var stageDir string
	var newVersionDir bool
	cleanupStage := func() {
		if stageDir != "" {
			_ = os.RemoveAll(stageDir)
		}
	}
	defer cleanupStage()

	if offlineInitial {
		setHarnessStep(result.Steps, "verify", harnessStepRunning, "离线恢复镜像初始版…")
		if err := installInitialHarnessVersion(cfg, toolID, target); err != nil {
			return fail("verify", "离线恢复初始版本失败："+err.Error())
		}
		newVersionDir = !versionExistedBefore
		if got, probeErr := probeHarnessVersion(cfg, toolID, harnessToolBin(cfg, toolID, target)); probeErr != nil || got != target {
			_ = os.RemoveAll(harnessVersionDir(cfg, toolID, target))
			if probeErr != nil {
				return fail("verify", "镜像初始版本核对失败："+probeErr.Error())
			}
			return fail("verify", fmt.Sprintf("镜像初始版本核对不一致：期望 %s，实际 %s", target, got))
		}
		if tool.ID == "dsh" {
			setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在执行 DSH profile 兼容性探测…")
			detail, profileErr := verifyHarnessDSHProfileForTarget(cfg, tool, target, harnessToolBin(cfg, toolID, target))
			if profileErr != nil {
				if !versionExistedBefore {
					_ = os.RemoveAll(harnessVersionDir(cfg, toolID, target))
				}
				return fail("verify", profileErr.Error()+"；已保留当前版本 "+firstNonEmpty(previous, "未知"))
			}
			setHarnessStep(result.Steps, "verify", harnessStepOK, "离线恢复镜像初始版，版本核对通过；"+detail)
		} else {
			setHarnessStep(result.Steps, "verify", harnessStepOK, "离线恢复镜像初始版，版本核对通过")
		}
	} else if alreadyInstalled {
		if got := detectHarnessVersion(cfg, toolID, harnessVersionDir(cfg, toolID, target)); got != "" && got != target {
			return fail("verify", fmt.Sprintf("已安装版本核对不一致：期望 %s，实际 %s", target, got))
		}
		if tool.ID == "dsh" {
			setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在执行 DSH profile 兼容性探测…")
			detail, profileErr := verifyHarnessDSHProfileForTarget(cfg, tool, target, harnessToolBin(cfg, toolID, target))
			if profileErr != nil {
				return fail("verify", profileErr.Error()+"；已保留当前版本 "+firstNonEmpty(previous, "未知"))
			}
			setHarnessStep(result.Steps, "verify", harnessStepOK, "本地版本已存在，完整性已核对；"+detail)
		} else {
			setHarnessStep(result.Steps, "verify", harnessStepOK, "本地版本已存在，完整性已核对")
		}
	} else {
		setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在查询 npm 元数据…")
		meta, metaErr := fetchHarnessNPMMetadata(ctx, cfg, tool.Package)
		if metaErr != nil {
			return fail("verify", "查询 npm 版本失败："+metaErr.Error())
		}
		versionMeta, ok := meta.Versions[target]
		if !ok {
			return fail("verify", fmt.Sprintf("npm registry 中不存在版本 %s", target))
		}
		if versionMeta.Version == "" {
			versionMeta.Version = target
		}
		setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在下载并校验安装包…")
		tarballPath, tempDir, downloadErr := harnessDownloadTarball(ctx, cfg, &versionMeta)
		if downloadErr != nil {
			return fail("verify", "下载或校验安装包失败："+downloadErr.Error())
		}
		defer os.RemoveAll(tempDir)
		setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在安装到临时目录…")
		stageRoot := filepath.Join(harnessRoot(cfg), "versions", tool.ID)
		if err := os.MkdirAll(stageRoot, 0o755); err != nil {
			return fail("verify", "创建版本目录失败："+err.Error())
		}
		staging, stageErr := os.MkdirTemp(stageRoot, ".staging-*")
		if stageErr != nil {
			return fail("verify", "创建临时安装目录失败："+stageErr.Error())
		}
		stageDir = staging
		if installErr := harnessInstallPackage(ctx, cfg, tool.ID, target, tarballPath, stageDir); installErr != nil {
			return fail("verify", "安装版本失败："+installErr.Error())
		}
		stagedBin := filepath.Join(stageDir, "bin", tool.ID)
		got, probeErr := probeHarnessVersion(cfg, toolID, stagedBin)
		if probeErr != nil {
			return fail("verify", "校验安装结果失败："+probeErr.Error())
		}
		if got != target {
			return fail("verify", fmt.Sprintf("安装后版本核对不一致：期望 %s，实际 %s", target, got))
		}
		verifyDetail := "安装包完整性与 --version 校验通过"
		if tool.ID == "dsh" {
			setHarnessStep(result.Steps, "verify", harnessStepRunning, "正在执行 DSH profile 兼容性探测…")
			detail, profileErr := verifyHarnessDSHProfileForTarget(cfg, tool, target, stagedBin)
			if profileErr != nil {
				return fail("verify", profileErr.Error()+"；已保留当前版本 "+firstNonEmpty(previous, "未知"))
			}
			verifyDetail += "；" + detail
		}
		if err := os.WriteFile(harnessVersionMarker(stageDir), []byte(target+"\n"), 0o644); err != nil {
			return fail("verify", "记录版本信息失败："+err.Error())
		}
		setHarnessStep(result.Steps, "verify", harnessStepOK, verifyDetail)
	}

	// Step 3: atomic switch with rollback on any failure.
	setHarnessStep(result.Steps, "switch", harnessStepRunning, "正在切换版本…")
	oldSelection := selection
	if stageDir != "" {
		finalDir := harnessVersionDir(cfg, tool.ID, target)
		if fileExists(finalDir) {
			_ = os.RemoveAll(finalDir)
		}
		if err := os.Rename(stageDir, finalDir); err != nil {
			return fail("switch", "切换版本目录失败："+err.Error())
		}
		stageDir = ""
		newVersionDir = !versionExistedBefore
	}
	selection = cloneHarnessSelection(oldSelection)
	selection.Current[tool.ID] = target
	if previous != "" && previous != target {
		selection.Previous[tool.ID] = previous
	}
	rollbackSwitch := func() {
		_ = writeHarnessSelection(cfg, oldSelection)
		_ = syncHarnessBinLinks(cfg, oldSelection)
		if newVersionDir {
			_ = os.RemoveAll(harnessVersionDir(cfg, tool.ID, target))
		}
	}
	if err := writeHarnessSelection(cfg, selection); err != nil {
		rollbackSwitch()
		return fail("switch", "保存版本选择失败："+err.Error())
	}
	if err := syncHarnessBinLinks(cfg, selection); err != nil {
		rollbackSwitch()
		return fail("switch", "切换可执行入口失败："+err.Error())
	}
	setHarnessStep(result.Steps, "switch", harnessStepOK, "已切换到 "+target)

	// Step 4: verify the final CLI link and the task entry wrapper chain.
	if entryErr := verifyHarnessTaskEntry(cfg, tool, target); entryErr != nil {
		rollbackSwitch()
		setHarnessStep(result.Steps, "switch", harnessStepOK, "已回退到 "+previous)
		return fail("entry", "核对任务入口失败，已回退："+entryErr.Error())
	}
	setHarnessStep(result.Steps, "entry", harnessStepOK, harnessTaskEntryReadyDetail(target))
	result.OK = true
	return result
}

func cloneHarnessSelection(selection harnessSelection) harnessSelection {
	copied := harnessSelection{
		Version: selection.Version,
		Initial: map[string]string{}, Current: map[string]string{}, Previous: map[string]string{},
	}
	for k, v := range selection.Initial {
		copied.Initial[k] = v
	}
	for k, v := range selection.Current {
		copied.Current[k] = v
	}
	for k, v := range selection.Previous {
		copied.Previous[k] = v
	}
	return copied
}

func harnessTaskEntryReadyDetail(version string) string {
	return "任务入口已指向 " + version + "；仅新任务生效，已运行任务不受影响；daemon 若未立即发现新版本可重启 daemon。"
}

func verifyHarnessBinLink(cfg Config, toolID, version string) error {
	link := harnessLinkPath(cfg, toolID)
	display := harnessDisplayPath(link, cfg.Home)
	info, err := os.Lstat(link)
	if err != nil {
		return fmt.Errorf("受管入口 %s 不可访问：%w", display, err)
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("受管入口 %s 不是版本软链", display)
	}
	target, err := os.Readlink(link)
	if err != nil {
		return fmt.Errorf("无法读取受管入口 %s 的软链目标：%w", display, err)
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	resolved := filepath.Clean(target)
	expected := filepath.Clean(harnessToolBin(cfg, toolID, version))
	if resolved != expected {
		return fmt.Errorf("受管入口 %s 的版本软链指向 %s，未指向目标版本 %s", display, harnessDisplayPath(resolved, cfg.Home), version)
	}
	return nil
}

func verifyHarnessTaskEntry(cfg Config, tool HarnessTool, version string) error {
	if err := verifyHarnessBinLink(cfg, tool.ID, version); err != nil {
		return err
	}
	got, err := probeHarnessVersion(cfg, tool.ID, harnessLinkPath(cfg, tool.ID))
	if err != nil {
		return fmt.Errorf("CLI 入口 %s 不可执行：%w", harnessDisplayPath(harnessLinkPath(cfg, tool.ID), cfg.Home), err)
	}
	if got != version {
		return fmt.Errorf("CLI 入口版本不一致：期望 %s，实际 %s", version, got)
	}
	if tool.Direct {
		return nil
	}
	wrapper := cfg.CodexWrapperPath
	if tool.ID == "dsh" {
		wrapper = cfg.DSHWrapperPath
	}
	if info, statErr := os.Stat(wrapper); statErr == nil {
		if info.IsDir() || info.Mode()&0o111 == 0 {
			return fmt.Errorf("任务入口 %s 不可执行", harnessDisplayPath(wrapper, cfg.Home))
		}
	}
	return nil
}

// harnessContainerStart records whether this is the first process start in a
// freshly created container. The marker lives on the writable container layer
// (not in a mounted volume), so normal restarts see it while a container
// rebuild starts fresh.
type harnessContainerInit struct {
	Version   int    `json:"version"`
	CreatedAt string `json:"created_at,omitempty"`
	Hostname  string `json:"hostname,omitempty"`
}

func (c *RuntimeController) detectContainerFirstStart() bool {
	cfg := c.cfg.withDefaults()
	if cfg.ContainerInitFile == "" {
		return false
	}
	if _, err := os.Stat(cfg.ContainerInitFile); err == nil {
		return false
	}
	host, _ := cfg.Hostname()
	record := harnessContainerInit{Version: 1, CreatedAt: cfg.Now().UTC().Format(time.RFC3339Nano), Hostname: host}
	raw, _ := json.MarshalIndent(record, "", "  ")
	if dir := filepath.Dir(cfg.ContainerInitFile); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return false
		}
	}
	if err := writeFileAtomic(cfg.ContainerInitFile, append(raw, '\n'), 0o644); err != nil {
		return false
	}
	return true
}

// ensureHarnessContainerStart updates first/normal-start tracking exactly once
// per controller lifetime.
func (c *RuntimeController) ensureHarnessContainerStart() bool {
	c.harnessStartMu.Lock()
	defer c.harnessStartMu.Unlock()
	if c.harnessStartChecked {
		return c.harnessContainerFirst
	}
	c.harnessContainerFirst = c.detectContainerFirstStart()
	c.harnessStartChecked = true
	return c.harnessContainerFirst
}

func (c *RuntimeController) harnessStartupTrigger() string {
	if c.ensureHarnessContainerStart() {
		return "container_first_start"
	}
	return "normal_restart"
}

func harnessTriggerText(trigger string) string {
	switch trigger {
	case "container_first_start":
		return "容器首次启动"
	case "normal_restart":
		return "普通重启"
	default:
		return "启动"
	}
}
