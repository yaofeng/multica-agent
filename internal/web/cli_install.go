package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// CLIVersionStampFile is written next to an installed multica binary. Its two
// lines are the version and the binary SHA-256, matching scripts/prepare.sh.
const CLIVersionStampFile = "multica.version"

var cliVersionPattern = regexp.MustCompile(`^[0-9A-Za-z._-]+$`)

// InstallCLIOptions controls InstallMulticaCLI. Zero values use Config
// defaults (~/.local/bin, configured offline dir, configured download base).
type InstallCLIOptions struct {
	Version         string
	InstallDir      string
	OfflineDir      string
	DownloadBaseURL string
	Force           bool
	HTTPClient      *http.Client
	// TrustedSHA256 overrides Config.CLITrustedSHA256 for online packages.
	TrustedSHA256 map[string]string
	// Progress reports step transitions. Step keys are "prepare", "verify",
	// "switch" and "verify_effective"; status is running/success/failed.
	Progress func(step, status, detail string)
	// TestHook is a test seam invoked at named phases ("before_switch",
	// "after_switch", "after_verify"); production leaves it nil.
	TestHook func(phase string) error
}

// InstallCLIResult summarizes a successful install without exposing secrets.
type InstallCLIResult struct {
	Version         string `json:"version"`
	Path            string `json:"path"`
	EffectivePath   string `json:"effective_path,omitempty"`
	Stamp           string `json:"stamp"`
	SHA256          string `json:"sha256"`
	Source          string `json:"source"`
	PreviousVersion string `json:"previous_version,omitempty"`
	Backup          string `json:"backup,omitempty"`
	BackupStamp     string `json:"backup_stamp,omitempty"`
	Executed        bool   `json:"executed"`
	Managed         bool   `json:"managed"`
	RolledBack      bool   `json:"rolled_back,omitempty"`
	RollbackOK      bool   `json:"rollback_ok,omitempty"`
	RecoveryRequire bool   `json:"recovery_required,omitempty"`
}

var (
	// ErrCLIPathConflict reports that the effective multica path is not the
	// managed install target. External paths are never overwritten.
	ErrCLIPathConflict = errors.New("当前调用路径与安装位置不一致")
	// ErrCLIRollbackFailed reports that a failed switch could not be restored.
	ErrCLIRollbackFailed = errors.New("切换失败后恢复原版本未完成")
)

// parseCLITrustedSHA256 parses MULTICA_CLI_TRUSTED_SHA256, a comma separated
// list of version=sha256 pairs. Invalid entries are ignored.
func parseCLITrustedSHA256(raw string) map[string]string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := map[string]string{}
	for _, entry := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\n' || r == '\t'
	}) {
		parts := strings.SplitN(entry, "=", 2)
		if len(parts) != 2 {
			continue
		}
		version := strings.TrimSpace(parts[0])
		digest := strings.ToLower(strings.TrimSpace(parts[1]))
		if !cliVersionPattern.MatchString(version) || len(digest) != 64 {
			continue
		}
		if _, err := hex.DecodeString(digest); err != nil {
			continue
		}
		out[version] = digest
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func trustedCLIDigest(cfg Config, options InstallCLIOptions, version string) string {
	if digest := strings.ToLower(strings.TrimSpace(options.TrustedSHA256[version])); len(digest) == 64 {
		return digest
	}
	return strings.ToLower(strings.TrimSpace(cfg.CLITrustedSHA256[version]))
}

func defaultCLIInstallVersion() string {
	if len(VerifiedMulticaCLIVersions) > 0 {
		return VerifiedMulticaCLIVersions[0]
	}
	return ""
}

func validateCLIVersion(version string) error {
	if strings.TrimSpace(version) == "" {
		return errors.New("未指定 multica CLI 版本")
	}
	if !cliVersionPattern.MatchString(version) {
		return fmt.Errorf("multica CLI 版本格式无效：%s", version)
	}
	if !isVerifiedMulticaCLIVersion(version) {
		return fmt.Errorf("multica CLI 版本 %s 不在已验证版本白名单内（%s），拒绝安装", version, strings.Join(VerifiedMulticaCLIVersions, "、"))
	}
	return nil
}

func sha256File(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func readCLIStamp(stampPath string) (version, digest string, ok bool) {
	raw, err := os.ReadFile(stampPath)
	if err != nil {
		return "", "", false
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) < 2 {
		return "", "", false
	}
	return strings.TrimSpace(lines[0]), strings.ToLower(strings.TrimSpace(lines[1])), true
}

func probeStagedCLIVersion(ctx context.Context, cfg Config, path string) (string, bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := cfg.CLIProbeTimeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(callCtx, path, "--version")
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil {
		return "", false
	}
	version := parseVersion("multica", output.String())
	return version, version != ""
}

func checksumFromSUMS(raw []byte, name string) (string, bool) {
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) < 2 {
			continue
		}
		file := strings.TrimPrefix(fields[1], "*")
		file = strings.TrimPrefix(strings.ReplaceAll(file, "\\", "/"), "./")
		if filepath.Base(file) != name {
			continue
		}
		digest := strings.ToLower(fields[0])
		if len(digest) == 64 {
			if _, err := hex.DecodeString(digest); err == nil {
				return digest, true
			}
		}
	}
	return "", false
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

func copyFileAtomic(src, dst string, mode os.FileMode) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return writeFileAtomic(dst, data, mode)
}

func extractMulticaFromTarGz(archivePath, destination string) error {
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gz, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	defer gz.Close()
	reader := tar.NewReader(gz)
	const maxBinarySize = 256 << 20
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		clean := filepath.Clean(header.Name)
		if strings.HasPrefix(clean, "..") || strings.Contains(clean, ".."+string(os.PathSeparator)) {
			continue
		}
		if filepath.Base(clean) != "multica" {
			continue
		}
		if header.Size > maxBinarySize {
			return errors.New("multica 二进制包体积超出限制")
		}
		out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(out, io.LimitReader(reader, maxBinarySize+1))
		closeErr := out.Close()
		if copyErr != nil {
			_ = os.Remove(destination)
			return copyErr
		}
		if closeErr != nil {
			_ = os.Remove(destination)
			return closeErr
		}
		if written > maxBinarySize {
			_ = os.Remove(destination)
			return errors.New("multica 二进制包体积超出限制")
		}
		return os.Chmod(destination, 0o755)
	}
	return errors.New("压缩包中未找到 multica 二进制")
}

func downloadCLIArchive(ctx context.Context, client *http.Client, url, destination string) error {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if ctx != nil && ctx.Err() != nil {
			return ctx.Err()
		}
		req, err := http.NewRequestWithContext(ctxOrBackground(ctx), http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			status := resp.StatusCode
			_ = resp.Body.Close()
			err = fmt.Errorf("下载 multica CLI 失败：HTTP %d", status)
			lastErr = err
			if status == http.StatusNotFound || status == http.StatusForbidden || status == http.StatusBadRequest {
				return err
			}
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
			continue
		}
		out, err := os.OpenFile(destination, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
		if err != nil {
			_ = resp.Body.Close()
			return err
		}
		_, copyErr := io.Copy(out, io.LimitReader(resp.Body, (256<<20)+1))
		closeErr := out.Close()
		_ = resp.Body.Close()
		if copyErr != nil {
			lastErr = copyErr
			_ = os.Remove(destination)
			time.Sleep(time.Duration(attempt+1) * 100 * time.Millisecond)
			continue
		}
		if closeErr != nil {
			_ = os.Remove(destination)
			return closeErr
		}
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("下载 multica CLI 失败")
	}
	return lastErr
}

func ctxOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func cliInstallBackupPath(path string, now time.Time) string {
	base := path + ".bak." + now.UTC().Format("20060102T150405Z")
	candidate := base
	for index := 1; ; index++ {
		if _, err := os.Lstat(candidate); os.IsNotExist(err) {
			return candidate
		}
		candidate = fmt.Sprintf("%s-%d", base, index)
	}
}

// CLIPathConflict reports whether the currently effective multica path differs
// from the managed install target. effective is empty when no multica is found.
func CLIPathConflict(cfg Config, installDir string) (effective string, conflict bool, detail string) {
	cfg = cfg.withDefaults()
	installDir = strings.TrimSpace(installDir)
	if installDir == "" {
		installDir = cfg.CLIInstallDir
	}
	target := filepath.Clean(filepath.Join(installDir, "multica"))
	if raw := strings.TrimSpace(cfg.MulticaCLI); raw != "" {
		effective = filepath.Clean(raw)
		if effective != target {
			return effective, true, fmt.Sprintf("MULTICA_CLI_PATH 指向 %s，与安装位置 %s 不一致；外部文件不会被覆盖。", effective, target)
		}
		return effective, false, ""
	}
	if cfg.LookPath != nil {
		if resolved, err := cfg.LookPath("multica"); err == nil && strings.TrimSpace(resolved) != "" {
			effective = filepath.Clean(resolved)
			if effective != target {
				return effective, true, fmt.Sprintf("PATH 解析到 %s，优先于安装位置 %s；外部文件不会被覆盖。", effective, target)
			}
			return effective, false, ""
		}
	}
	return "", false, ""
}

// EffectiveCLIPath returns the path a multica invocation would use, falling
// back to the managed install target when PATH does not resolve one.
func EffectiveCLIPath(cfg Config, installDir string) string {
	effective, conflict, _ := CLIPathConflict(cfg, installDir)
	if effective != "" {
		return effective
	}
	_ = conflict
	return filepath.Clean(filepath.Join(installDir, "multica"))
}

func verifyEffectiveCLI(ctx context.Context, cfg Config, targetPath, version string) (string, error) {
	installDir := filepath.Dir(targetPath)
	effective, conflict, detail := CLIPathConflict(cfg, installDir)
	if conflict {
		return "", fmt.Errorf("%w：%s", ErrCLIPathConflict, detail)
	}
	if effective == "" {
		effective = targetPath
	}
	if filepath.Clean(effective) != filepath.Clean(targetPath) {
		return "", fmt.Errorf("%w：%s", ErrCLIPathConflict, effective)
	}
	probed, ok := probeStagedCLIVersion(ctx, cfg, effective)
	if !ok {
		return "", errors.New("无法执行已安装的 multica CLI，未能核对生效版本")
	}
	if probed != version {
		return "", fmt.Errorf("已安装 multica CLI 报告版本 %s，与目标版本 %s 不一致", probed, version)
	}
	if !isVerifiedMulticaCLIVersion(version) {
		return "", fmt.Errorf("multica CLI 版本 %s 未通过登录门禁验证", version)
	}
	return effective, nil
}

func reportCLIProgress(options InstallCLIOptions, step, status, detail string) {
	if options.Progress != nil {
		options.Progress(step, status, detail)
	}
}

func runCLITestHook(options InstallCLIOptions, phase string) error {
	if options.TestHook != nil {
		return options.TestHook(phase)
	}
	return nil
}

func restoreCLIFile(path, backup string, existed bool) error {
	if existed {
		if backup == "" {
			return errors.New("缺少备份文件")
		}
		if err := os.Rename(backup, path); err != nil {
			return err
		}
		return nil
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// InstallMulticaCLI installs a whitelisted multica CLI version into
// InstallDir (~/.local/bin by default). Offline directories supply a verified
// `multica` binary plus SHA256SUMS; otherwise the release tarball is downloaded
// from the configured base URL. The previous binary and version stamp are
// backed up before the atomic switch and restored if switching or the
// post-switch effective-path verification fails.
func InstallMulticaCLI(ctx context.Context, cfg Config, options InstallCLIOptions) (InstallCLIResult, error) {
	cfg = cfg.withDefaults()
	if ctx == nil {
		ctx = context.Background()
	}
	version := strings.TrimSpace(options.Version)
	if version == "" {
		version = defaultCLIInstallVersion()
	}
	if err := validateCLIVersion(version); err != nil {
		return InstallCLIResult{}, err
	}
	installDir := strings.TrimSpace(options.InstallDir)
	if installDir == "" {
		installDir = cfg.CLIInstallDir
	}
	if installDir == "" {
		installDir = filepath.Join(cfg.Home, ".local", "bin")
	}
	installDir = filepath.Clean(installDir)

	reportCLIProgress(options, "prepare", "running", "正在准备安装目录与暂存文件")
	if _, conflict, detail := CLIPathConflict(cfg, installDir); conflict {
		err := fmt.Errorf("%w：%s", ErrCLIPathConflict, detail)
		reportCLIProgress(options, "prepare", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		err = fmt.Errorf("无法创建安装目录：%v", err)
		reportCLIProgress(options, "prepare", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	info, err := os.Lstat(installDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		err = errors.New("安装目录不是安全目录")
		reportCLIProgress(options, "prepare", "failed", err.Error())
		return InstallCLIResult{}, err
	}
	targetPath := filepath.Join(installDir, "multica")
	stampPath := filepath.Join(installDir, CLIVersionStampFile)

	var previousVersion string
	targetExisted := false
	targetManaged := false
	if existingInfo, statErr := os.Lstat(targetPath); statErr == nil {
		targetExisted = true
		if existingInfo.Mode().IsRegular() {
			if stampVersion, stampDigest, ok := readCLIStamp(stampPath); ok {
				previousVersion = stampVersion
				if existingDigest, hashErr := sha256File(targetPath); hashErr == nil && existingDigest == stampDigest {
					targetManaged = true
				}
			}
		}
	} else if !os.IsNotExist(statErr) {
		err = fmt.Errorf("无法检查已有 multica：%v", statErr)
		reportCLIProgress(options, "prepare", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	stampExisted := false
	if _, statErr := os.Lstat(stampPath); statErr == nil {
		stampExisted = true
	}

	stageDir, err := os.MkdirTemp(installDir, ".multica-install-*")
	if err != nil {
		err = fmt.Errorf("无法创建暂存目录：%v", err)
		reportCLIProgress(options, "prepare", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	defer os.RemoveAll(stageDir)
	stagedPath := filepath.Join(stageDir, "multica")
	reportCLIProgress(options, "prepare", "success", "已准备安装目录与暂存文件")

	reportCLIProgress(options, "verify", "running", "正在校验安装包与版本")
	offlineDir := strings.TrimSpace(options.OfflineDir)
	if offlineDir == "" {
		offlineDir = strings.TrimSpace(cfg.CLIOfflineDir)
	}
	source := ""
	if offlineDir != "" {
		source = "offline"
		candidate := filepath.Join(offlineDir, "multica")
		sumsPath := filepath.Join(offlineDir, "SHA256SUMS")
		info, err := os.Lstat(candidate)
		if err != nil || !info.Mode().IsRegular() {
			err = fmt.Errorf("离线目录 %s 缺少普通文件 multica", offlineDir)
			reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
			return InstallCLIResult{}, err
		}
		rawSums, err := os.ReadFile(sumsPath)
		if err != nil {
			err = fmt.Errorf("离线目录 %s 缺少 SHA256SUMS", offlineDir)
			reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
			return InstallCLIResult{}, err
		}
		expected, ok := checksumFromSUMS(rawSums, "multica")
		if !ok {
			err = errors.New("SHA256SUMS 中未找到 multica 校验值")
			reportCLIProgress(options, "verify", "failed", err.Error())
			return InstallCLIResult{}, err
		}
		actual, err := sha256File(candidate)
		if err != nil {
			reportCLIProgress(options, "verify", "failed", "无法读取离线 multica 校验值")
			return InstallCLIResult{}, err
		}
		if actual != expected {
			err = fmt.Errorf("离线 multica 二进制 SHA-256 校验失败（期望 %s，实际 %s）", expected, actual)
			reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
			return InstallCLIResult{}, err
		}
		if stampVersion, stampDigest, ok := readCLIStamp(filepath.Join(offlineDir, CLIVersionStampFile)); ok {
			if stampDigest != actual {
				err = errors.New("离线 multica.version 的 SHA-256 与二进制不一致")
				reportCLIProgress(options, "verify", "failed", err.Error())
				return InstallCLIResult{}, err
			}
			if stampVersion != version {
				err = fmt.Errorf("离线 multica.version 版本为 %s，与目标版本 %s 不一致", stampVersion, version)
				reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
				return InstallCLIResult{}, err
			}
		}
		if err := copyFileAtomic(candidate, stagedPath, 0o755); err != nil {
			err = fmt.Errorf("准备离线安装包失败：%v", err)
			reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
			return InstallCLIResult{}, err
		}
	} else {
		source = "online"
		baseURL := strings.TrimSpace(options.DownloadBaseURL)
		if baseURL == "" {
			baseURL = strings.TrimSpace(cfg.CLIDownloadBaseURL)
		}
		if baseURL == "" {
			baseURL = DefaultCLIDownloadBase
		}
		url := strings.TrimRight(baseURL, "/") + "/v" + version + "/multica-cli-" + version + "-linux-amd64.tar.gz"
		archivePath := filepath.Join(stageDir, "multica.tar.gz")
		if err := downloadCLIArchive(ctx, options.HTTPClient, url, archivePath); err != nil {
			reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
			return InstallCLIResult{}, err
		}
		if err := extractMulticaFromTarGz(archivePath, stagedPath); err != nil {
			err = fmt.Errorf("解压 multica 安装包失败：%v", err)
			reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
			return InstallCLIResult{}, err
		}
	}
	if err := os.Chmod(stagedPath, 0o755); err != nil {
		err = fmt.Errorf("设置 multica 可执行权限失败：%v", err)
		reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	stagedDigest, err := sha256File(stagedPath)
	if err != nil {
		reportCLIProgress(options, "verify", "failed", "无法计算安装包 SHA-256")
		return InstallCLIResult{}, err
	}
	if trusted := trustedCLIDigest(cfg, options, version); trusted != "" && trusted != stagedDigest {
		err = fmt.Errorf("multica CLI 安装包与可信 SHA-256 不一致（期望 %s，实际 %s）", trusted, stagedDigest)
		reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	probed, probedOK := probeStagedCLIVersion(ctx, cfg, stagedPath)
	if !probedOK {
		// Offline packages may be installed for another host architecture; only
		// accept them when the accompanying stamp already pins version and hash.
		if source == "offline" {
			stampVersion, stampDigest, ok := readCLIStamp(filepath.Join(offlineDir, CLIVersionStampFile))
			if !ok || stampVersion != version || stampDigest != stagedDigest {
				err = errors.New("无法验证 multica CLI 版本（--version 探测失败且无匹配版本戳）")
				reportCLIProgress(options, "verify", "failed", err.Error())
				return InstallCLIResult{}, err
			}
		} else {
			err = errors.New("下载的 multica CLI 无法执行或无法读取版本，拒绝安装")
			reportCLIProgress(options, "verify", "failed", err.Error())
			return InstallCLIResult{}, err
		}
	} else if probed != version {
		err = fmt.Errorf("multica CLI 报告版本 %s，与目标版本 %s 不一致，拒绝安装", probed, version)
		reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	if err := runCLITestHook(options, "verify"); err != nil {
		reportCLIProgress(options, "verify", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	digest := stagedDigest
	reportCLIProgress(options, "verify", "success", "安装包校验通过，版本与目标一致")

	reportCLIProgress(options, "switch", "running", "正在备份原文件并切换版本")
	if err := runCLITestHook(options, "before_switch"); err != nil {
		reportCLIProgress(options, "switch", "failed", sanitizeStepText(err.Error()))
		return InstallCLIResult{}, err
	}
	backupPath := ""
	backupStampPath := ""
	targetBackedUp := false
	stampBackedUp := false
	rollback := func(cause error) (InstallCLIResult, error) {
		rollbackErr := error(nil)
		if targetBackedUp {
			if err := restoreCLIFile(targetPath, backupPath, targetExisted); err != nil {
				rollbackErr = err
			}
		} else if !targetExisted {
			if err := restoreCLIFile(targetPath, "", false); err != nil && rollbackErr == nil {
				rollbackErr = err
			}
		}
		if stampBackedUp {
			if err := restoreCLIFile(stampPath, backupStampPath, stampExisted); err != nil && rollbackErr == nil {
				rollbackErr = err
			}
		} else if !stampExisted {
			if err := restoreCLIFile(stampPath, "", false); err != nil && rollbackErr == nil {
				rollbackErr = err
			}
		}
		reportCLIProgress(options, "switch", "failed", sanitizeStepText(cause.Error()))
		if rollbackErr != nil {
			message := fmt.Sprintf("%v；恢复原版本未完成（备份二进制：%s，备份版本记录：%s）。请人工核对：确认 %s 与 %s 的当前内容，必要时将备份文件改名回原位后重新检测。", cause, backupPath, backupStampPath, targetPath, stampPath)
			reportCLIProgress(options, "verify_effective", "skipped", "未执行")
			return InstallCLIResult{Version: version, Path: targetPath, Stamp: stampPath, SHA256: digest, Source: source, PreviousVersion: previousVersion, Backup: backupPath, BackupStamp: backupStampPath, Managed: targetManaged, RolledBack: true, RollbackOK: false, RecoveryRequire: true},
				fmt.Errorf("%w：%s", ErrCLIRollbackFailed, message)
		}
		reportCLIProgress(options, "verify_effective", "skipped", "未执行")
		return InstallCLIResult{Version: version, Path: targetPath, Stamp: stampPath, SHA256: digest, Source: source, PreviousVersion: previousVersion, Backup: backupPath, BackupStamp: backupStampPath, Managed: targetManaged, RolledBack: true, RollbackOK: true},
			fmt.Errorf("%v；已恢复原版本。", cause)
	}
	if targetExisted {
		backupPath = cliInstallBackupPath(targetPath, cfg.Now())
		if err := os.Rename(targetPath, backupPath); err != nil {
			return rollback(fmt.Errorf("备份已有 multica 失败：%v", err))
		}
		targetBackedUp = true
	}
	if stampExisted {
		backupStampPath = cliInstallBackupPath(stampPath, cfg.Now())
		if err := os.Rename(stampPath, backupStampPath); err != nil {
			return rollback(fmt.Errorf("备份已有版本记录失败：%v", err))
		}
		stampBackedUp = true
	}
	if err := installStagedCLI(stagedPath, targetPath, stampPath, version, digest, &stagedPath); err != nil {
		return rollback(err)
	}
	if err := runCLITestHook(options, "after_switch"); err != nil {
		return rollback(err)
	}
	reportCLIProgress(options, "switch", "success", "已备份原文件并切换至新版本")

	reportCLIProgress(options, "verify_effective", "running", "正在核对实际调用路径、版本与登录门禁")
	effectivePath, err := verifyEffectiveCLI(ctx, cfg, targetPath, version)
	if err == nil {
		err = runCLITestHook(options, "after_verify")
	}
	if err != nil {
		return rollback(err)
	}
	reportCLIProgress(options, "verify_effective", "success", "已核对实际调用路径与版本")
	return InstallCLIResult{
		Version: version, Path: targetPath, EffectivePath: effectivePath, Stamp: stampPath,
		SHA256: digest, Source: source, PreviousVersion: previousVersion,
		Backup: backupPath, BackupStamp: backupStampPath, Executed: probedOK, Managed: true,
	}, nil
}

func installStagedCLI(stagedPath, targetPath, stampPath, version, digest string, stagedPtr *string) error {
	if err := os.Rename(stagedPath, targetPath); err != nil {
		// Cross-device fallback: atomic copy within target directory.
		if copyErr := copyFileAtomic(stagedPath, targetPath, 0o755); copyErr != nil {
			return fmt.Errorf("安装 multica CLI 失败：%v", err)
		}
		_ = os.Remove(stagedPath)
	} else {
		*stagedPtr = ""
	}
	if err := os.Chmod(targetPath, 0o755); err != nil {
		return err
	}
	stamp := version + "\n" + digest + "\n"
	if err := writeFileAtomic(stampPath, []byte(stamp), 0o600); err != nil {
		return fmt.Errorf("写入 multica 版本戳失败：%v", err)
	}
	return nil
}

// RunInstallCLI is the `runtime-manager install-cli` entrypoint. It returns a
// shell exit code and writes only concise status lines to stdout/stderr.
func RunInstallCLI(cfg Config, args []string) int {
	cfg = cfg.withDefaults()
	fs := flag.NewFlagSet("install-cli", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	version := fs.String("version", defaultCLIInstallVersion(), "已验证的 multica CLI 版本")
	installDir := fs.String("install-dir", cfg.CLIInstallDir, "安装目录（默认 ~/.local/bin）")
	offlineDir := fs.String("offline-dir", cfg.CLIOfflineDir, "离线目录（包含 multica 与 SHA256SUMS）")
	downloadBase := fs.String("download-base-url", cfg.CLIDownloadBaseURL, "在线下载基础 URL")
	force := fs.Bool("force", false, "忽略已有非托管二进制备份")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	result, err := InstallMulticaCLI(ctx, cfg, InstallCLIOptions{
		Version:         *version,
		InstallDir:      *installDir,
		OfflineDir:      *offlineDir,
		DownloadBaseURL: *downloadBase,
		Force:           *force,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "install-cli: %v\n", err)
		return 1
	}
	fmt.Printf("installed multica %s to %s (source=%s sha256=%s)\n", result.Version, result.Path, result.Source, result.SHA256)
	if result.Backup != "" {
		fmt.Printf("backup=%s\n", result.Backup)
	}
	return 0
}
