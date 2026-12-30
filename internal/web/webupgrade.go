package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// upgradePlan describes the already prepared target of a standalone upgrade.
// The web process prepares the target binary and then starts an independent
// systemd --user transient unit that performs the switch, restart, verification
// and rollback so it survives the restart of multica-web.service itself.
type upgradePlan struct {
	TargetVersion string
	OldTarget     string
	LibDir        string
	TargetDir     string
	Unit          string
	Systemctl     string
	DataDir       string
	ProbeURL      string
}

type upgradeHooks struct {
	verifyBinary  func(ctx context.Context, cfg Config, targetDir, version string) error
	switchCurrent func(libDir, target string) error
	restart       func(ctx context.Context, cfg Config, plan upgradePlan) error
	verifyService func(ctx context.Context, cfg Config, plan upgradePlan) error
	sleep         func(ctx context.Context, delay time.Duration) error
	now           func() time.Time
}

type upgradeStartOutcome struct {
	OK            bool
	Status        int
	TargetVersion string
	Message       string
	Error         string
}

func validInstallTargetName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 128 {
		return false
	}
	for _, r := range name {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r == '.' || r == '_' || r == '-':
		default:
			return false
		}
	}
	return true
}

func resolveSystemctlPath(cfg Config, explicit string) (string, error) {
	name := strings.TrimSpace(explicit)
	if name == "" {
		name = strings.TrimSpace(cfg.Systemctl)
	}
	if name == "" {
		name = DefaultSystemctl
	}
	if strings.ContainsRune(name, os.PathSeparator) {
		return name, nil
	}
	lookup := cfg.LookPath
	if lookup == nil {
		lookup = exec.LookPath
	}
	resolved, err := lookup(name)
	if err != nil || strings.TrimSpace(resolved) == "" {
		return "", errors.New("systemctl 不可用")
	}
	return resolved, nil
}

func systemctlEnvFor(cfg Config) []string {
	if cfg.Environ != nil {
		if env := cfg.Environ(); env != nil {
			return env
		}
	}
	return os.Environ()
}

func runSystemctlAction(ctx context.Context, cfg Config, explicit, action, unit string, timeout time.Duration) error {
	resolved, err := resolveSystemctlPath(cfg, explicit)
	if err != nil {
		return err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(callCtx, resolved, "--user", action, unit)
	cmd.Env = systemctlEnvFor(cfg)
	output, err := cmd.CombinedOutput()
	if err != nil {
		text := oneLineMessage(string(output), 200)
		if text == "" {
			text = oneLineMessage(err.Error(), 200)
		}
		return fmt.Errorf("systemctl %s 失败：%s", action, text)
	}
	return nil
}

func querySystemdUnit(ctx context.Context, cfg Config, explicit, unit string) (int, string, error) {
	resolved, err := resolveSystemctlPath(cfg, explicit)
	if err != nil {
		return 0, "", err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, resolved, "--user", "show", unit,
		"--property=MainPID,ActiveState", "--no-pager")
	cmd.Env = systemctlEnvFor(cfg)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return 0, "", fmt.Errorf("systemctl show 失败")
	}
	pid := 0
	active := ""
	for _, line := range strings.Split(stdout.String(), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "MainPID":
			if parsed, err := strconv.Atoi(strings.TrimSpace(value)); err == nil && parsed > 0 {
				pid = parsed
			}
		case "ActiveState":
			active = strings.TrimSpace(value)
		}
	}
	return pid, active, nil
}

func upgradeProbeURL(cfg Config) string {
	scheme := strings.ToLower(strings.TrimSpace(cfg.Scheme))
	if scheme == "" {
		scheme = SchemeHTTP
	}
	if scheme != SchemeHTTP && scheme != SchemeHTTPS {
		return ""
	}
	host, port, err := net.SplitHostPort(cfg.ListenAddr)
	if err != nil || port == "" || port == "0" {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return scheme + "://" + net.JoinHostPort(host, port) + "/"
}

func probeUpgradeHTTP(ctx context.Context, targetURL string) error {
	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, // loopback self-signed in native deployments
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return errors.New("健康检查地址无效")
	}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("新版本服务尚未响应")
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
	if response.StatusCode < 200 || response.StatusCode >= 400 {
		return fmt.Errorf("新版本服务返回 HTTP %d", response.StatusCode)
	}
	return nil
}

func switchCurrentSymlink(libDir, target string) error {
	if !validInstallTargetName(target) {
		return fmt.Errorf("无效的版本目录名 %q", target)
	}
	current := filepath.Join(libDir, "current")
	if info, err := os.Lstat(current); err == nil {
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("%s 不是软链接", current)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	tmpLink := filepath.Join(libDir, fmt.Sprintf(".current.tmp.%d.%d", os.Getpid(), time.Now().UnixNano()))
	_ = os.Remove(tmpLink)
	if err := os.Symlink(target, tmpLink); err != nil {
		return err
	}
	if err := os.Rename(tmpLink, current); err != nil {
		_ = os.Remove(tmpLink)
		return err
	}
	if dir, err := os.Open(libDir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func detectManagedInstall(cfg Config) (managedInstall, error) {
	libDir := filepath.Clean(cfg.StandaloneLibDir)
	if !filepath.IsAbs(libDir) {
		return managedInstall{}, errors.New("受管安装目录不是绝对路径")
	}
	current := filepath.Join(libDir, "current")
	info, err := os.Lstat(current)
	if err != nil {
		if os.IsNotExist(err) {
			return managedInstall{}, fmt.Errorf("未找到受管安装 %s", current)
		}
		return managedInstall{}, err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return managedInstall{}, fmt.Errorf("%s 不是软链接", current)
	}
	link, err := os.Readlink(current)
	if err != nil {
		return managedInstall{}, fmt.Errorf("无法读取 %s", current)
	}
	oldTarget := strings.TrimSpace(link)
	if filepath.IsAbs(oldTarget) {
		oldTarget = filepath.Base(oldTarget)
	}
	if !validInstallTargetName(oldTarget) {
		return managedInstall{}, fmt.Errorf("无法确认 %s 指向的版本目录", current)
	}
	oldBinary := filepath.Join(libDir, oldTarget, "runtime-manager")
	if binaryInfo, err := os.Lstat(oldBinary); err != nil || !binaryInfo.Mode().IsRegular() {
		return managedInstall{}, fmt.Errorf("版本目录 %s 缺少 runtime-manager", oldTarget)
	}
	executable, err := cfg.Executable()
	if err != nil || strings.TrimSpace(executable) == "" {
		return managedInstall{}, errors.New("无法定位当前程序路径")
	}
	resolvedExecutable, err := filepath.EvalSymlinks(executable)
	if err != nil {
		return managedInstall{}, errors.New("无法解析当前程序路径")
	}
	resolvedExpected, err := filepath.EvalSymlinks(filepath.Join(current, "runtime-manager"))
	if err != nil {
		return managedInstall{}, errors.New("无法解析受管安装路径")
	}
	if filepath.Clean(resolvedExecutable) != filepath.Clean(resolvedExpected) {
		return managedInstall{}, fmt.Errorf("当前进程不是由受管安装启动的")
	}
	systemctl, err := resolveSystemctlPath(cfg, "")
	if err != nil {
		return managedInstall{}, err
	}
	return managedInstall{LibDir: libDir, OldTarget: oldTarget, Systemctl: systemctl}, nil
}

type managedInstall struct {
	LibDir    string
	OldTarget string
	Systemctl string
}

func downloadUpgradeFile(ctx context.Context, cfg Config, url, dest string, limit int64) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return errors.New("下载地址无效")
	}
	request.Header.Set("User-Agent", "multica-runtime-manager/"+VersionLabel(currentVersionFor(cfg)))
	client := *cfg.UpdateHTTPClient
	// Downloads are bounded by the request/prepare context rather than the
	// short metadata request timeout.
	client.Timeout = 0
	response, err := client.Do(request)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return errors.New("下载超时或已取消")
		}
		return errors.New("无法连接 Release 下载地址")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusNotFound {
			return fmt.Errorf("缺少发布资产（HTTP 404）")
		}
		return fmt.Errorf("下载返回 HTTP %d", response.StatusCode)
	}
	file, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	written, copyErr := io.Copy(file, io.LimitReader(response.Body, limit+1))
	if copyErr == nil && written > limit {
		copyErr = errors.New("下载文件过大")
	}
	if syncErr := file.Sync(); copyErr == nil {
		copyErr = syncErr
	}
	if closeErr := file.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = os.Remove(dest)
		return copyErr
	}
	return nil
}

func parseChecksumFile(raw []byte) (string, error) {
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		digest := strings.ToLower(fields[0])
		if len(digest) == 64 {
			if _, err := hex.DecodeString(digest); err == nil {
				return digest, nil
			}
		}
	}
	return "", errors.New("校验文件格式无效")
}

func fileSHA256(path string) (string, error) {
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

func ensureUpgradeTargetDir(targetDir string) error {
	info, err := os.Lstat(targetDir)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("目标版本目录 %s 不是普通目录", targetDir)
		}
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(targetDir)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func extractUpgradeArchive(archivePath, version, arch, targetDir string) error {
	root := fmt.Sprintf("multica-web-standalone-linux-%s-%s", arch, version)
	expectedBinary := root + "/runtime-manager"
	expectedVersion := root + "/VERSION"
	file, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return errors.New("安装包不是有效的 gzip 归档")
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	tempBinary := ""
	cleanup := func() {
		if tempBinary != "" {
			_ = os.Remove(tempBinary)
		}
	}
	defer cleanup()
	packageVersion := ""
	foundVersion := false
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return errors.New("安装包归档已损坏")
		}
		name := strings.TrimPrefix(header.Name, "./")
		cleaned := path.Clean(name)
		if cleaned == "." || strings.HasPrefix(cleaned, "/") || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return errors.New("安装包包含不安全的路径")
		}
		switch cleaned {
		case expectedBinary:
			if header.Typeflag != tar.TypeReg {
				return errors.New("安装包内的 runtime-manager 不是普通文件")
			}
			if tempBinary != "" {
				return errors.New("安装包包含重复的 runtime-manager")
			}
			if header.Size <= 0 || header.Size > MaxUpgradeArchiveBytes {
				return errors.New("安装包内的 runtime-manager 大小无效")
			}
			temp, err := os.CreateTemp(targetDir, ".runtime-manager.tmp.*")
			if err != nil {
				return err
			}
			name := temp.Name()
			if err := temp.Chmod(0o755); err != nil {
				_ = temp.Close()
				_ = os.Remove(name)
				return err
			}
			written, copyErr := io.Copy(temp, io.LimitReader(tarReader, header.Size+1))
			if copyErr == nil && written != header.Size {
				copyErr = errors.New("安装包内的 runtime-manager 不完整")
			}
			if syncErr := temp.Sync(); copyErr == nil {
				copyErr = syncErr
			}
			if closeErr := temp.Close(); copyErr == nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(name)
				return copyErr
			}
			tempBinary = name
		case expectedVersion:
			if header.Typeflag != tar.TypeReg {
				return errors.New("安装包内的 VERSION 不是普通文件")
			}
			raw, err := io.ReadAll(io.LimitReader(tarReader, 128))
			if err != nil {
				return errors.New("无法读取安装包内的 VERSION")
			}
			packageVersion = strings.TrimSpace(string(raw))
			foundVersion = true
		}
	}
	if !foundVersion {
		return errors.New("安装包缺少 VERSION 文件")
	}
	if packageVersion != version {
		return fmt.Errorf("安装包内版本 %q 与目标版本 %s 不一致", packageVersion, version)
	}
	if tempBinary == "" {
		return errors.New("安装包缺少 runtime-manager")
	}
	destination := filepath.Join(targetDir, "runtime-manager")
	if err := os.Rename(tempBinary, destination); err != nil {
		return err
	}
	tempBinary = ""
	if err := writeFileAtomic(filepath.Join(targetDir, "VERSION"), []byte(version+"\n"), 0o644); err != nil {
		return err
	}
	if dir, err := os.Open(targetDir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

// prepareUpgradeBinary downloads, verifies and extracts only runtime-manager
// for the verified target version into targetDir. Existing current symlink and
// running version are untouched on every failure path.
func prepareUpgradeBinary(ctx context.Context, cfg Config, release releaseInfo, targetDir string) error {
	cfg = cfg.withDefaults()
	arch := cfg.UpgradePlatformArch
	archiveName := upgradeArchiveName(release.Version, arch)
	checksumName := archiveName + ".sha256"
	if !release.Assets[archiveName] {
		return fmt.Errorf("Release v%s 缺少安装包 %s", release.Version, archiveName)
	}
	if !release.Assets[checksumName] {
		return fmt.Errorf("Release v%s 缺少校验文件 %s", release.Version, checksumName)
	}
	if err := ensureUpgradeTargetDir(targetDir); err != nil {
		return err
	}
	tempDir, err := os.MkdirTemp(cfg.DataDir, ".web-upgrade-*")
	if err != nil {
		return fmt.Errorf("无法创建临时目录：%v", err)
	}
	defer os.RemoveAll(tempDir)
	baseURL := strings.TrimRight(cfg.ReleaseDownloadBaseURL, "/") + "/" + release.Token + "/"
	checksumPath := filepath.Join(tempDir, "archive.sha256")
	if err := downloadUpgradeFile(ctx, cfg, baseURL+checksumName, checksumPath, 4096); err != nil {
		return fmt.Errorf("下载校验文件失败：%v", err)
	}
	checksumRaw, err := os.ReadFile(checksumPath)
	if err != nil {
		return err
	}
	expected, err := parseChecksumFile(checksumRaw)
	if err != nil {
		return err
	}
	archivePath := filepath.Join(tempDir, archiveName)
	if err := downloadUpgradeFile(ctx, cfg, baseURL+archiveName, archivePath, MaxUpgradeArchiveBytes); err != nil {
		return fmt.Errorf("下载安装包失败：%v", err)
	}
	actual, err := fileSHA256(archivePath)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return errors.New("安装包 SHA-256 校验失败")
	}
	if err := extractUpgradeArchive(archivePath, release.Version, arch, targetDir); err != nil {
		return err
	}
	return nil
}

func defaultUpgradeHooks(cfg Config) upgradeHooks {
	return upgradeHooks{
		verifyBinary: func(ctx context.Context, cfg Config, targetDir, version string) error {
			binary := filepath.Join(targetDir, "runtime-manager")
			output, err := cfg.RunCommand(ctx, binary, "version")
			if err != nil {
				return fmt.Errorf("无法运行目标程序")
			}
			line := strings.TrimSpace(strings.SplitN(string(output), "\n", 2)[0])
			if normalizeCurrentVersion(line) != version {
				return fmt.Errorf("目标程序报告版本 %q，期望 %s", strings.TrimSpace(line), version)
			}
			return nil
		},
		switchCurrent: switchCurrentSymlink,
		restart: func(ctx context.Context, cfg Config, plan upgradePlan) error {
			return runSystemctlAction(ctx, cfg, plan.Systemctl, "restart", plan.Unit, 30*time.Second)
		},
		verifyService: func(ctx context.Context, cfg Config, plan upgradePlan) error {
			deadline := cfg.Now().Add(DefaultUpgradeVerifyTimeout)
			lastErr := "新版本服务尚未就绪"
			for {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				pid, active, err := querySystemdUnit(ctx, cfg, plan.Systemctl, plan.Unit)
				if err == nil && active == "active" && pid > 0 {
					exe, readErr := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
					if readErr == nil {
						exe = strings.TrimSuffix(exe, " (deleted)")
						expected := filepath.Join(plan.TargetDir, "runtime-manager")
						if filepath.Clean(exe) == filepath.Clean(expected) {
							if plan.ProbeURL == "" {
								return nil
							}
							if probeErr := probeUpgradeHTTP(ctx, plan.ProbeURL); probeErr == nil {
								return nil
							} else {
								lastErr = probeErr.Error()
							}
						} else {
							lastErr = "运行进程不是新版本"
						}
					} else {
						lastErr = "无法确认新进程"
					}
				} else if err != nil {
					lastErr = err.Error()
				} else if active != "active" || pid <= 0 {
					lastErr = "服务未处于运行状态"
				}
				if !cfg.Now().Before(deadline) {
					return errors.New(lastErr)
				}
				if err := defaultUpdateSleep(ctx, DefaultUpgradeVerifyPoll); err != nil {
					return err
				}
			}
		},
		sleep: defaultUpdateSleep,
		now:   cfg.Now,
	}
}

func fillUpgradeHooks(cfg Config, hooks upgradeHooks) upgradeHooks {
	defaults := defaultUpgradeHooks(cfg)
	if hooks.verifyBinary == nil {
		hooks.verifyBinary = defaults.verifyBinary
	}
	if hooks.switchCurrent == nil {
		hooks.switchCurrent = defaults.switchCurrent
	}
	if hooks.restart == nil {
		hooks.restart = defaults.restart
	}
	if hooks.verifyService == nil {
		hooks.verifyService = defaults.verifyService
	}
	if hooks.sleep == nil {
		hooks.sleep = defaults.sleep
	}
	if hooks.now == nil {
		hooks.now = defaults.now
	}
	return hooks
}

// runUpgradePlan switches current, restarts only multica-web.service, verifies
// the new process version and availability, and switches back with a restart
// when startup verification fails. The outcome is recorded in DataDir so it
// survives the restart and is visible after the administrator logs in again.
func runUpgradePlan(ctx context.Context, cfg Config, plan upgradePlan, hooks upgradeHooks) webUpgradeRecord {
	cfg = cfg.withDefaults()
	hooks = fillUpgradeHooks(cfg, hooks)
	record := webUpgradeRecord{TargetVersion: plan.TargetVersion, OldVersion: plan.OldTarget}
	finish := func(status, message string) webUpgradeRecord {
		record.Status = status
		record.Message = oneLineMessage(message, 300)
		record.At = hooks.now().UTC().Format(time.RFC3339Nano)
		_ = writeUpgradeRecord(cfg, record)
		return record
	}
	if err := hooks.verifyBinary(ctx, cfg, plan.TargetDir, plan.TargetVersion); err != nil {
		return finish(upgradeRecordFailed, "目标程序版本校验失败："+err.Error()+"；已保持原版本")
	}
	if err := hooks.switchCurrent(plan.LibDir, plan.TargetVersion); err != nil {
		return finish(upgradeRecordFailed, "切换 current 失败："+err.Error()+"；已保持原版本")
	}
	rollback := func(reason string) webUpgradeRecord {
		if err := hooks.switchCurrent(plan.LibDir, plan.OldTarget); err != nil {
			return finish(upgradeRecordFailed, reason+"；回滚到 v"+plan.OldTarget+" 失败："+err.Error())
		}
		if err := hooks.restart(ctx, cfg, plan); err != nil {
			return finish(upgradeRecordFailed, reason+"；已切回 v"+plan.OldTarget+"，但重启旧版本失败："+err.Error())
		}
		return finish(upgradeRecordFailed, reason+"；已切回 v"+plan.OldTarget+" 并重启服务")
	}
	if err := hooks.restart(ctx, cfg, plan); err != nil {
		return rollback("重启 " + plan.Unit + " 失败：" + err.Error())
	}
	if err := hooks.verifyService(ctx, cfg, plan); err != nil {
		return rollback("新版本启动校验失败：" + err.Error())
	}
	return finish(upgradeRecordSuccess, "已升级至 v"+plan.TargetVersion)
}

func sanitizeSystemdUnitPart(value string) string {
	var builder strings.Builder
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
			builder.WriteRune(r)
		case r >= 'a' && r <= 'z':
			builder.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			builder.WriteRune(r)
		case r == '.' || r == '_' || r == '-':
			builder.WriteRune(r)
		default:
			builder.WriteRune('_')
		}
	}
	out := builder.String()
	if out == "" {
		return "upgrade"
	}
	return out
}

// defaultLaunchUpgrade starts a detached systemd --user transient unit that
// runs the helper subcommand, so the switch, restart, verification and
// rollback continue even after the current web process is restarted.
func defaultLaunchUpgrade(ctx context.Context, cfg Config, helperPath string, plan upgradePlan) error {
	cfg = cfg.withDefaults()
	lookup := cfg.LookPath
	if lookup == nil {
		lookup = exec.LookPath
	}
	systemdRun, err := lookup("systemd-run")
	if err != nil || strings.TrimSpace(systemdRun) == "" {
		return errors.New("systemd-run 不可用")
	}
	if info, err := os.Lstat(helperPath); err != nil || !info.Mode().IsRegular() {
		return errors.New("受管安装缺少升级辅助程序")
	}
	unitName := fmt.Sprintf("multica-web-upgrade-%s-%d", sanitizeSystemdUnitPart(plan.TargetVersion), time.Now().UnixNano())
	args := []string{
		"--user", "--quiet", "--collect",
		"--unit=" + unitName,
		"--property=Type=oneshot",
		"--", helperPath, "web-upgrade-helper",
		"--target-version", plan.TargetVersion,
		"--old-target", plan.OldTarget,
		"--lib-dir", plan.LibDir,
		"--target-dir", plan.TargetDir,
		"--unit", plan.Unit,
		"--systemctl", plan.Systemctl,
		"--data-dir", plan.DataDir,
		"--probe-url", plan.ProbeURL,
	}
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(callCtx, systemdRun, args...)
	cmd.Env = systemctlEnvFor(cfg)
	output, err := cmd.CombinedOutput()
	if err != nil {
		detail := oneLineMessage(strings.TrimSpace(string(output)), 200)
		if detail == "" {
			detail = oneLineMessage(err.Error(), 200)
		}
		return fmt.Errorf("systemd-run 失败：%s", detail)
	}
	return nil
}

// upgradeHelperStartDelay leaves time for the HTTP 202 upgrade response to
// reach the browser before the helper switches current and restarts the web
// service, avoiding the response being cut off by the restart.
const upgradeHelperStartDelay = 1500 * time.Millisecond

// RunUpgradeHelper is the `runtime-manager web-upgrade-helper` entry point used
// by the detached systemd --user upgrade task.
func RunUpgradeHelper(cfg Config, args []string) int {
	cfg = cfg.withDefaults()
	plan := upgradePlan{Unit: DefaultWebServiceUnit}
	for index := 0; index < len(args); index++ {
		name := args[index]
		if index+1 >= len(args) {
			fmt.Fprintf(cfg.Stderr, "web-upgrade-helper: %s requires a value\n", name)
			return 2
		}
		value := args[index+1]
		index++
		switch name {
		case "--target-version":
			plan.TargetVersion = value
		case "--old-target":
			plan.OldTarget = value
		case "--lib-dir":
			plan.LibDir = value
		case "--target-dir":
			plan.TargetDir = value
		case "--unit":
			plan.Unit = value
		case "--systemctl":
			plan.Systemctl = value
		case "--data-dir":
			plan.DataDir = value
		case "--probe-url":
			plan.ProbeURL = value
		default:
			fmt.Fprintf(cfg.Stderr, "web-upgrade-helper: unknown argument %q\n", name)
			return 2
		}
	}
	if _, ok := parseVersionParts(plan.TargetVersion); !ok || !validInstallTargetName(plan.OldTarget) ||
		plan.LibDir == "" || plan.TargetDir == "" || plan.Unit == "" {
		fmt.Fprintln(cfg.Stderr, "web-upgrade-helper: missing or invalid arguments")
		return 2
	}
	if cfg.DataDir == "" {
		cfg.DataDir = plan.DataDir
	}
	if plan.DataDir != "" {
		cfg.DataDir = plan.DataDir
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := defaultUpdateSleep(ctx, upgradeHelperStartDelay); err != nil {
		fmt.Fprintln(cfg.Stderr, "web-upgrade-helper: "+err.Error())
		return 1
	}
	record := runUpgradePlan(ctx, cfg, plan, upgradeHooks{})
	if record.Status == upgradeRecordSuccess {
		fmt.Fprintln(cfg.Stdout, "web-upgrade-helper: "+record.Message)
		return 0
	}
	fmt.Fprintln(cfg.Stderr, "web-upgrade-helper: "+record.Message)
	return 1
}

func (m *webUpdateManager) beginUpgrade() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.upgrading {
		return false
	}
	m.upgrading = true
	m.launchedAt = time.Time{}
	return true
}

func (m *webUpdateManager) upgradingActive() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.upgrading
}

func (m *webUpdateManager) cancelUpgrade() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.upgrading = false
	m.launchedAt = time.Time{}
}

func (m *webUpdateManager) markUpgradeLaunched() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.launchedAt = m.cfg.Now()
}

// StartUpgrade validates the request server-side, re-checks the latest stable
// release, prepares and verifies the standalone bundle, and launches the
// detached upgrade helper. Clients cannot choose a download URL or command.
func (m *webUpdateManager) StartUpgrade(ctx context.Context) upgradeStartOutcome {
	cfg := m.cfg
	if !cfg.NativeMode {
		return upgradeStartOutcome{Status: http.StatusForbidden, Error: containerUpgradeMessage}
	}
	current := currentVersionFor(cfg)
	if current == "" {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: "当前版本未知，无法自动升级。"}
	}
	platformOS := cfg.UpgradePlatformOS
	if platformOS == "" {
		platformOS = runtime.GOOS
	}
	arch := cfg.UpgradePlatformArch
	if arch == "" {
		arch = runtime.GOARCH
	}
	if platformOS != "linux" || (arch != "amd64" && arch != "arm64") {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: fmt.Sprintf("当前平台 %s/%s 不支持自动升级。", platformOS, arch)}
	}
	if !m.beginUpgrade() {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: "升级正在进行中，请勿重复提交。"}
	}
	launched := false
	defer func() {
		if !launched {
			m.cancelUpgrade()
		}
	}()
	release, err := m.fetchRelease(ctx)
	if err != nil {
		return upgradeStartOutcome{Status: http.StatusBadGateway, Error: "检查 GitHub Release 失败：" + oneLineMessage(err.Error(), 200)}
	}
	if comparison, ok := compareVersions(release.Version, current); !ok || comparison <= 0 {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: "当前已是最新版本。"}
	}
	archiveName := upgradeArchiveName(release.Version, arch)
	if !release.Assets[archiveName] {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: fmt.Sprintf("Release v%s 缺少安装包 %s，已保持原版本。", release.Version, archiveName)}
	}
	if !release.Assets[archiveName+".sha256"] {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: fmt.Sprintf("Release v%s 缺少校验文件 %s.sha256，已保持原版本。", release.Version, archiveName)}
	}
	install, err := detectManagedInstall(cfg)
	if err != nil {
		return upgradeStartOutcome{Status: http.StatusConflict, Error: "无法确认受管安装：" + oneLineMessage(err.Error(), 200) + "，已保持原版本。"}
	}
	targetDir := filepath.Join(install.LibDir, release.Version)
	prepareCtx, cancelPrepare := context.WithTimeout(ctx, 4*time.Minute)
	defer cancelPrepare()
	if err := m.prepareUpgrade(prepareCtx, cfg, release, targetDir); err != nil {
		return upgradeStartOutcome{Status: http.StatusBadGateway, Error: "升级准备失败：" + oneLineMessage(err.Error(), 200) + "，已保持原版本。"}
	}
	helperPath := filepath.Join(install.LibDir, install.OldTarget, "runtime-manager")
	plan := upgradePlan{
		TargetVersion: release.Version,
		OldTarget:     install.OldTarget,
		LibDir:        install.LibDir,
		TargetDir:     targetDir,
		Unit:          cfg.WebServiceUnit,
		Systemctl:     install.Systemctl,
		DataDir:       cfg.DataDir,
		ProbeURL:      upgradeProbeURL(cfg),
	}
	if err := m.launchUpgrade(ctx, cfg, helperPath, plan); err != nil {
		return upgradeStartOutcome{Status: http.StatusInternalServerError, Error: "启动升级任务失败：" + oneLineMessage(err.Error(), 200) + "，已保持原版本。"}
	}
	m.markUpgradeLaunched()
	launched = true
	return upgradeStartOutcome{
		OK:            true,
		Status:        http.StatusAccepted,
		TargetVersion: release.Version,
		Message:       "升级已提交，服务将短暂重启，请稍后重新登录查看结果。",
	}
}
