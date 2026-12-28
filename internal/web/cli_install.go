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
}

// InstallCLIResult summarizes a successful install without exposing secrets.
type InstallCLIResult struct {
	Version  string `json:"version"`
	Path     string `json:"path"`
	Stamp    string `json:"stamp"`
	SHA256   string `json:"sha256"`
	Source   string `json:"source"`
	Backup   string `json:"backup,omitempty"`
	Executed bool   `json:"executed"`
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

// InstallMulticaCLI installs a whitelisted multica CLI version into
// InstallDir (~/.local/bin by default). Offline directories supply a verified
// `multica` binary plus SHA256SUMS; otherwise the signed release tarball is
// downloaded from the configured base URL. Existing non-managed binaries are
// moved to a timestamped backup before replacement.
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
	if err := os.MkdirAll(installDir, 0o755); err != nil {
		return InstallCLIResult{}, fmt.Errorf("无法创建安装目录：%v", err)
	}
	info, err := os.Lstat(installDir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return InstallCLIResult{}, errors.New("安装目录不是安全目录")
	}
	targetPath := filepath.Join(installDir, "multica")
	stampPath := filepath.Join(installDir, CLIVersionStampFile)

	stageDir, err := os.MkdirTemp(installDir, ".multica-install-*")
	if err != nil {
		return InstallCLIResult{}, fmt.Errorf("无法创建暂存目录：%v", err)
	}
	defer os.RemoveAll(stageDir)
	stagedPath := filepath.Join(stageDir, "multica")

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
			return InstallCLIResult{}, fmt.Errorf("离线目录 %s 缺少普通文件 multica", offlineDir)
		}
		rawSums, err := os.ReadFile(sumsPath)
		if err != nil {
			return InstallCLIResult{}, fmt.Errorf("离线目录 %s 缺少 SHA256SUMS", offlineDir)
		}
		expected, ok := checksumFromSUMS(rawSums, "multica")
		if !ok {
			return InstallCLIResult{}, errors.New("SHA256SUMS 中未找到 multica 校验值")
		}
		actual, err := sha256File(candidate)
		if err != nil {
			return InstallCLIResult{}, err
		}
		if actual != expected {
			return InstallCLIResult{}, fmt.Errorf("离线 multica 二进制 SHA-256 校验失败（期望 %s，实际 %s）", expected, actual)
		}
		if stampVersion, stampDigest, ok := readCLIStamp(filepath.Join(offlineDir, CLIVersionStampFile)); ok {
			if stampDigest != actual {
				return InstallCLIResult{}, errors.New("离线 multica.version 的 SHA-256 与二进制不一致")
			}
			if stampVersion != version {
				return InstallCLIResult{}, fmt.Errorf("离线 multica.version 版本为 %s，与目标版本 %s 不一致", stampVersion, version)
			}
		}
		if err := copyFileAtomic(candidate, stagedPath, 0o755); err != nil {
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
			return InstallCLIResult{}, err
		}
		if err := extractMulticaFromTarGz(archivePath, stagedPath); err != nil {
			return InstallCLIResult{}, err
		}
	}
	if err := os.Chmod(stagedPath, 0o755); err != nil {
		return InstallCLIResult{}, err
	}
	probed, probedOK := probeStagedCLIVersion(ctx, cfg, stagedPath)
	if !probedOK {
		// Offline packages may be installed for another host architecture; only
		// accept them when the accompanying stamp already pins version and hash.
		if source == "offline" {
			stampVersion, stampDigest, ok := readCLIStamp(filepath.Join(offlineDir, CLIVersionStampFile))
			actual, hashErr := sha256File(stagedPath)
			if !ok || hashErr != nil || stampVersion != version || stampDigest != actual {
				return InstallCLIResult{}, errors.New("无法验证 multica CLI 版本（--version 探测失败且无匹配版本戳）")
			}
		} else {
			return InstallCLIResult{}, errors.New("下载的 multica CLI 无法执行或无法读取版本，拒绝安装")
		}
	} else if probed != version {
		return InstallCLIResult{}, fmt.Errorf("multica CLI 报告版本 %s，与目标版本 %s 不一致，拒绝安装", probed, version)
	}
	digest, err := sha256File(stagedPath)
	if err != nil {
		return InstallCLIResult{}, err
	}
	if existingInfo, err := os.Lstat(targetPath); err == nil {
		managed := false
		if existingInfo.Mode().IsRegular() {
			if _, stampDigest, ok := readCLIStamp(stampPath); ok {
				if existingDigest, hashErr := sha256File(targetPath); hashErr == nil && existingDigest == stampDigest {
					managed = true
				}
			}
		}
		if !managed && !options.Force {
			backup := cliInstallBackupPath(targetPath, cfg.Now())
			if err := os.Rename(targetPath, backup); err != nil {
				return InstallCLIResult{}, fmt.Errorf("备份已有 multica 失败：%v", err)
			}
			if err := installStagedCLI(stagedPath, targetPath, stampPath, version, digest, &stagedPath); err != nil {
				_ = os.Rename(backup, targetPath)
				return InstallCLIResult{}, err
			}
			return InstallCLIResult{Version: version, Path: targetPath, Stamp: stampPath, SHA256: digest, Source: source, Backup: backup, Executed: probedOK}, nil
		}
	}
	if err := installStagedCLI(stagedPath, targetPath, stampPath, version, digest, &stagedPath); err != nil {
		return InstallCLIResult{}, err
	}
	return InstallCLIResult{Version: version, Path: targetPath, Stamp: stampPath, SHA256: digest, Source: source, Executed: probedOK}, nil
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
