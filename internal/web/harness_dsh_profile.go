package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	harnessDSHProfileBundleEnv        = "MULTICA_DSH_PROFILE_BUNDLE"
	harnessDSHLegacyProfileBundle     = "dsh-profile-multica"
	harnessDSHProfileInstallWait      = 2 * time.Minute
	harnessDSHProfileBundleDirName    = "dsh-bundle"
	harnessDSHProfileBundleFileName   = "dsh-runtime.tgz"
	harnessDSHProfileBundleMaxBytes   = 128 << 20
	harnessDSHProfileBundleSourceEnv  = "env"
	harnessDSHProfileBundleSourceData = "bundled"

	dshProfileStateOK             = "ok"
	dshProfileStateMissing        = "missing"
	dshProfileStateInvalid        = "invalid"
	dshProfileStateLegacy         = "legacy"
	dshProfileStateRuntimeMissing = "runtime_missing"
)

// HarnessDSHProfileView is the network-free profile/bundle status shown on the
// DSH card. It lets operators initialize the profile from the bundled release
// artifact or upload a local tgz without needing GitHub access.
type HarnessDSHProfileView struct {
	State           string `json:"state"`
	OK              bool   `json:"ok"`
	Reason          string `json:"reason,omitempty"`
	Detail          string `json:"detail,omitempty"`
	BundleAvailable bool   `json:"bundle_available"`
	BundleDisabled  bool   `json:"bundle_disabled,omitempty"`
	BundleSource    string `json:"bundle_source,omitempty"`
	BundlePath      string `json:"bundle_path,omitempty"`
	BundleDisplay   string `json:"bundle_display,omitempty"`
}

// NeedsAttention controls whether the Harness DSH card renders the whole
// "DSH 运行时 profile" section. A ready profile with a local bundle needs no
// user action, so the section (status, paths, upload button and note) is
// hidden; missing/invalid/disabled profiles or a missing bundle keep the
// diagnostic and upload fallback visible.
func (v HarnessDSHProfileView) NeedsAttention() bool {
	return !v.OK || !v.BundleAvailable
}

func (v HarnessDSHProfileView) StateLabel() string {
	switch v.State {
	case dshProfileStateOK:
		return "已就绪"
	case dshProfileStateMissing:
		return "未初始化"
	case dshProfileStateRuntimeMissing:
		return "缺少运行时"
	case dshProfileStateLegacy:
		return "需手动迁移"
	default:
		return "不合法"
	}
}

func (v HarnessDSHProfileView) StateTone() string {
	if v.OK {
		return "ok"
	}
	if v.State == dshProfileStateLegacy {
		return "warn"
	}
	return "warn"
}

func (v HarnessDSHProfileView) BundleLabel() string {
	if !v.BundleAvailable {
		if v.BundleSource == harnessDSHProfileBundleSourceEnv {
			return "已禁用（环境变量为空）"
		}
		return "未找到本地 bundle"
	}
	if v.BundleSource == harnessDSHProfileBundleSourceEnv {
		return "已通过环境变量配置"
	}
	return "已使用本地/内置 bundle"
}

// dshProfileStatus describes whether the host's multica DSH profile is usable
// before a version is switched. DSH resolves profile bundles from
// package.json's dsh.profile.bundles; a cordis.patch.yml on its own (or a
// dependencies entry without the bundle list) is not a usable profile.
type dshProfileStatus struct {
	State        string
	Dir          string
	ManifestPath string
	Bundles      []string
	Reason       string
}

func (s dshProfileStatus) OK() bool {
	return s.State == dshProfileStateOK
}

func (s dshProfileStatus) AutoFixable() bool {
	switch s.State {
	case dshProfileStateMissing, dshProfileStateInvalid, dshProfileStateRuntimeMissing:
		return true
	}
	return false
}

// dshHomeDirFor mirrors harnessProbeEnvironment's DSH_HOME/HOME resolution so
// profile checks and repairs act on the same directory the probe reads.
func dshHomeDirFor(cfg Config, baseEnv []string) string {
	cfg = cfg.withDefaults()
	if value := strings.TrimSpace(environmentValue(baseEnv, "DSH_HOME")); value != "" {
		return value
	}
	if value := strings.TrimSpace(cfg.Env("DSH_HOME")); value != "" {
		return value
	}
	if value := strings.TrimSpace(environmentValue(cfg.Environ(), "DSH_HOME")); value != "" {
		return value
	}
	home := strings.TrimSpace(environmentValue(baseEnv, "HOME"))
	if home == "" {
		home = cfg.Home
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".dsh")
}

func dshProfileDirFor(cfg Config, baseEnv []string) string {
	home := dshHomeDirFor(cfg, baseEnv)
	if home == "" {
		return ""
	}
	return filepath.Join(home, "profiles", harnessDSHProbeProfile)
}

func parseDSHProfileBundles(doc map[string]any) []string {
	dsh, _ := doc["dsh"].(map[string]any)
	profile, _ := dsh["profile"].(map[string]any)
	raw, _ := profile["bundles"].([]any)
	bundles := make([]string, 0, len(raw))
	for _, item := range raw {
		if name, ok := item.(string); ok {
			if trimmed := strings.TrimSpace(name); trimmed != "" {
				bundles = append(bundles, trimmed)
			}
		}
	}
	return bundles
}

func dshProfileHasRuntimePackage(dir string) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "@multica-ai", "dsh-runtime", "package.json")); err == nil {
		return true
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "node_modules", ".pnpm", "@multica-ai+dsh-runtime@*", "node_modules", "@multica-ai", "dsh-runtime", "package.json")); err == nil && len(matches) > 0 {
		return true
	}
	return false
}

func dshProfileHasLegacyDependency(doc map[string]any) bool {
	if deps, ok := doc["dependencies"].(map[string]any); ok {
		if _, exists := deps[harnessDSHLegacyProfileBundle]; exists {
			return true
		}
	}
	return false
}

func inspectDSHProfile(cfg Config, baseEnv []string) dshProfileStatus {
	cfg = cfg.withDefaults()
	dir := dshProfileDirFor(cfg, baseEnv)
	status := dshProfileStatus{
		Dir:          dir,
		ManifestPath: filepath.Join(dir, "package.json"),
	}
	if dir == "" {
		status.State = dshProfileStateInvalid
		status.Reason = "无法确定 DSH_HOME 目录"
		return status
	}
	raw, err := os.ReadFile(status.ManifestPath)
	if errors.Is(err, os.ErrNotExist) {
		status.State = dshProfileStateMissing
		status.Reason = "未找到 " + harnessDisplayPath(status.ManifestPath, cfg.Home)
		return status
	}
	if err != nil {
		status.State = dshProfileStateInvalid
		status.Reason = "无法读取 " + harnessDisplayPath(status.ManifestPath, cfg.Home)
		return status
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		status.State = dshProfileStateInvalid
		status.Reason = "package.json 不是有效的 JSON"
		return status
	}
	status.Bundles = parseDSHProfileBundles(doc)
	hasRuntime := false
	for _, bundle := range status.Bundles {
		if bundle == harnessDSHPluginPackage {
			hasRuntime = true
			break
		}
	}
	if !hasRuntime {
		for _, bundle := range status.Bundles {
			if bundle == harnessDSHLegacyProfileBundle {
				status.State = dshProfileStateLegacy
				status.Reason = "旧版 profile 仍在加载 " + harnessDSHLegacyProfileBundle
				return status
			}
		}
		if dshProfileHasLegacyDependency(doc) {
			status.State = dshProfileStateLegacy
			status.Reason = "旧版 profile 仍依赖 " + harnessDSHLegacyProfileBundle
			return status
		}
		status.State = dshProfileStateInvalid
		status.Reason = "package.json 的 dsh.profile.bundles 未包含 " + harnessDSHPluginPackage
		return status
	}
	if !dshProfileHasRuntimePackage(dir) {
		status.State = dshProfileStateRuntimeMissing
		status.Reason = "profile 声明了 " + harnessDSHPluginPackage + "，但 node_modules 中未安装该 bundle"
		return status
	}
	status.State = dshProfileStateOK
	return status
}

func dshProfileGuidance(cfg Config, status dshProfileStatus) string {
	cfg = cfg.withDefaults()
	manifest := harnessDisplayPath(status.ManifestPath, cfg.Home)
	dir := harnessDisplayPath(status.Dir, cfg.Home)
	bundle := resolveDSHProfileBundle(cfg)
	bundleDisabled := bundle.Configured && strings.TrimSpace(bundle.Path) == ""
	bundleHint := fmt.Sprintf("请在 Harness 页 DSH 卡片上传 %s 的 .tgz，或设置 %s=<tgz> 后重试自动安装。", harnessDSHPluginPackage, harnessDSHProfileBundleEnv)
	if bundleDisabled {
		bundleHint = fmt.Sprintf("当前已通过 %s= 显式禁用本地 bundle 与上传；如需自动初始化，请移除该空值配置或设置为 .tgz 路径后重启 Web。", harnessDSHProfileBundleEnv)
	} else if bundle.Path != "" {
		bundleHint = fmt.Sprintf("已找到本地 bundle（%s）；可在 Harness 页重试 DSH 安装/切换自动初始化，或上传新的 bundle .tgz。", harnessDisplayPath(bundle.Path, cfg.Home))
	}
	legacyUploadHint := "可在 Harness 页上传该 bundle .tgz。"
	if bundleDisabled {
		legacyUploadHint = fmt.Sprintf("当前已通过 %s= 显式禁用本地 bundle 与上传；如需上传或自动初始化，请先移除该空值配置或设置为 .tgz 路径后重启 Web。", harnessDSHProfileBundleEnv)
	}
	switch status.State {
	case dshProfileStateMissing:
		return fmt.Sprintf("缺少 DSH profile：未找到 %s。%s", manifest, bundleHint)
	case dshProfileStateInvalid:
		return fmt.Sprintf("DSH profile 不合法（%s）：%s。请确保 %s/dsh.profile.bundles 包含 %s，且该 bundle 已安装到 profile；仅写 dependencies 不会加载运行时。%s",
			dir, status.Reason, filepath.Join(dir, "package.json"), harnessDSHPluginPackage, bundleHint)
	case dshProfileStateLegacy:
		return fmt.Sprintf("DSH profile 需要手动迁移（%s）：%s。请备份 profile，安装兼容的 %s bundle 并将 dsh.profile.bundles 改为加载 %s（仅写 dependencies 不会加载运行时）；%s",
			dir, status.Reason, harnessDSHPluginPackage, harnessDSHPluginPackage, legacyUploadHint)
	case dshProfileStateRuntimeMissing:
		return fmt.Sprintf("DSH profile 缺少运行时（%s）：%s。%s", dir, status.Reason, bundleHint)
	}
	return ""
}

// Test seam for installing the configured DSH runtime bundle into a profile.
var harnessDSHProfileBundleInstall = defaultDSHProfileBundleInstall

type dshBundleResolution struct {
	Path       string
	Source     string
	Configured bool
}

func defaultDSHProfileBundlePath(cfg Config) string {
	cfg = cfg.withDefaults()
	if strings.TrimSpace(cfg.DataDir) == "" {
		return ""
	}
	return filepath.Join(cfg.DataDir, harnessDSHProfileBundleDirName, harnessDSHProfileBundleFileName)
}

func dshBundleFileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// dshProfileBundleEnvValue reports both the env value and whether the variable
// is present at all, so an explicitly empty MULTICA_DSH_PROFILE_BUNDLE can keep
// its documented "disable automatic install" meaning on standalone hosts that
// ship a bundled tgz.
func dshProfileBundleEnvValue(cfg Config) (string, bool) {
	if value := strings.TrimSpace(cfg.Env(harnessDSHProfileBundleEnv)); value != "" {
		return value, true
	}
	for _, entry := range cfg.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if ok && name == harnessDSHProfileBundleEnv {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// resolveDSHProfileBundle selects the local bundle used for automatic profile
// initialization. An explicit MULTICA_DSH_PROFILE_BUNDLE always wins, including
// a broken path or an explicit empty value (disabled), so operator choices stay
// visible. Otherwise standalone installations use the release-bundled (or
// page-uploaded) stable data-dir copy.
func resolveDSHProfileBundle(cfg Config) dshBundleResolution {
	cfg = cfg.withDefaults()
	if bundle, explicit := dshProfileBundleEnvValue(cfg); explicit {
		return dshBundleResolution{Path: bundle, Source: harnessDSHProfileBundleSourceEnv, Configured: true}
	}
	bundled := defaultDSHProfileBundlePath(cfg)
	if dshBundleFileExists(bundled) {
		return dshBundleResolution{Path: bundled, Source: harnessDSHProfileBundleSourceData}
	}
	return dshBundleResolution{}
}

func configuredDSHProfileBundle(cfg Config) string {
	return resolveDSHProfileBundle(cfg).Path
}

func dshProfileBundleUploadDestination(cfg Config) string {
	cfg = cfg.withDefaults()
	if bundle, explicit := dshProfileBundleEnvValue(cfg); explicit {
		return bundle
	}
	return defaultDSHProfileBundlePath(cfg)
}

func ensureDSHProfileBundleManifest(status dshProfileStatus) error {
	dir := filepath.Dir(status.ManifestPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	doc := map[string]any{}
	if raw, err := os.ReadFile(status.ManifestPath); err == nil && strings.TrimSpace(string(raw)) != "" {
		if err := json.Unmarshal(raw, &doc); err != nil {
			return fmt.Errorf("无法解析 %s：%v", harnessDisplayPath(status.ManifestPath, ""), err)
		}
	}
	if doc == nil {
		doc = map[string]any{}
	}
	if _, ok := doc["name"]; !ok {
		doc["name"] = "dsh-profile-" + harnessDSHProbeProfile
	}
	if _, ok := doc["private"]; !ok {
		doc["private"] = true
	}
	dsh, _ := doc["dsh"].(map[string]any)
	if dsh == nil {
		dsh = map[string]any{}
		doc["dsh"] = dsh
	}
	profile, _ := dsh["profile"].(map[string]any)
	if profile == nil {
		profile = map[string]any{}
		dsh["profile"] = profile
	}
	bundles := make([]string, 0, 2)
	existing, _ := profile["bundles"].([]any)
	for _, item := range existing {
		name, _ := item.(string)
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		bundles = append(bundles, name)
	}
	found := false
	for _, bundle := range bundles {
		if bundle == harnessDSHPluginPackage {
			found = true
			break
		}
	}
	if !found {
		bundles = append(bundles, harnessDSHPluginPackage)
	}
	values := make([]any, 0, len(bundles))
	for _, bundle := range bundles {
		values = append(values, bundle)
	}
	profile["bundles"] = values
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(status.ManifestPath, append(raw, '\n'), 0o644)
}

type dshPnpmMissingError struct {
	Detail string
}

func (e *dshPnpmMissingError) Error() string {
	return e.Detail
}

func dshPnpmMissingGuidance(cfg Config, baseEnv []string) string {
	cfg = cfg.withDefaults()
	envPath := "~/.config/multica-web/env"
	if strings.TrimSpace(cfg.Home) != "" {
		envPath = harnessDisplayPath(filepath.Join(cfg.Home, ".config", "multica-web", "env"), cfg.Home)
	}
	logPath := "~/.dsh/profiles/multica/.plugin-manager/logs/pnpm.log"
	if dir := dshProfileDirFor(cfg, baseEnv); strings.TrimSpace(dir) != "" {
		logPath = harnessDisplayPath(filepath.Join(dir, ".plugin-manager", "logs", "pnpm.log"), cfg.Home)
	}
	return fmt.Sprintf("自动安装 DSH profile 需要 pnpm，但 Harness PATH 中未找到。请运行 `npm install -g pnpm` 并用 `command -v pnpm` 取得 bin 目录，在 %s 的 PATH 加入该目录（如 PATH=/path/to/bin:/usr/local/bin:/usr/bin:/bin），然后 `systemctl --user restart multica-web.service` 后重试。日志：%s", envPath, logPath)
}

func dshOutputIndicatesMissingPnpm(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(lower, "spawn pnpm enoent") ||
		strings.Contains(lower, "pnpm was not found") ||
		strings.Contains(lower, "pnpm: not found") ||
		strings.Contains(lower, "pnpm: command not found")
}

func defaultDSHProfileBundleInstall(ctx context.Context, cfg Config, binPath, bundlePath string, baseEnv []string) error {
	cfg = cfg.withDefaults()
	if strings.TrimSpace(binPath) == "" {
		return errors.New("DSH 可执行文件不存在，无法安装 profile bundle")
	}
	env := harnessProbeEnvironment(cfg, baseEnv)
	if !probeHarnessDependency(cfg, baseEnv, "pnpm").Available {
		// Try the same automatic repair exposed on the Harness page before
		// failing: bundled offline package, corepack, then existing npm.
		_ = repairHarnessDependencies(ctx, cfg, baseEnv, []string{"pnpm"})
		if !probeHarnessDependency(cfg, baseEnv, "pnpm").Available {
			return &dshPnpmMissingError{Detail: dshPnpmMissingGuidance(cfg, baseEnv)}
		}
	}
	env = append(env, "npm_config_update_notifier=false", "npm_config_fund=false", "npm_config_audit=false")
	cmd := exec.CommandContext(ctx, binPath, "plugin", "--profile", harnessDSHProbeProfile, "add", bundlePath)
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err != nil {
		if dshOutputIndicatesMissingPnpm(string(output)) {
			return &dshPnpmMissingError{Detail: dshPnpmMissingGuidance(cfg, baseEnv)}
		}
		detail := redactHarnessError(strings.TrimSpace(string(output)))
		if detail == "" {
			detail = err.Error()
		}
		return fmt.Errorf("dsh plugin --profile %s add 安装 bundle 失败：%s", harnessDSHProbeProfile, detail)
	}
	status := inspectDSHProfile(cfg, baseEnv)
	if status.OK() {
		return nil
	}
	if status.State == dshProfileStateMissing {
		return fmt.Errorf("dsh plugin --profile %s add 报告成功但未创建 profile：%s", harnessDSHProbeProfile, status.Reason)
	}
	if status.AutoFixable() {
		if err := ensureDSHProfileBundleManifest(status); err != nil {
			return err
		}
		status = inspectDSHProfile(cfg, baseEnv)
		if status.OK() {
			return nil
		}
	}
	return fmt.Errorf("dsh plugin --profile %s add 后 profile 仍不可用：%s", harnessDSHProbeProfile, status.Reason)
}

func installDSHProfileBundle(ctx context.Context, cfg Config, binPath, bundlePath string, baseEnv []string) error {
	bundlePath = strings.TrimSpace(bundlePath)
	if bundlePath == "" {
		return errors.New("未找到 DSH runtime bundle（" + harnessDSHProfileBundleEnv + " 未配置且安装包未内置）")
	}
	raw, err := readDSHBundleManifest(bundlePath)
	if err != nil {
		return fmt.Errorf("DSH runtime bundle 无效（%s）：%v", bundlePath, err)
	}
	manifest, ok := parseDSHPluginManifest(raw, harnessDSHPluginPackage, "bundle")
	if !ok || manifest.Name != harnessDSHPluginPackage {
		return fmt.Errorf("DSH runtime bundle 无效（%s）：包名不是 %s", bundlePath, harnessDSHPluginPackage)
	}
	return harnessDSHProfileBundleInstall(ctx, cfg, binPath, bundlePath, baseEnv)
}

// ensureDSHProfileReady verifies the multica profile before probing. When a
// repairable profile problem is found and a local bundle is available (explicit
// MULTICA_DSH_PROFILE_BUNDLE or the bundled standalone data-dir copy), it
// installs the bundle once and re-checks the manifest.
func ensureDSHProfileReady(ctx context.Context, cfg Config, binPath string, baseEnv []string) (bool, error) {
	status := inspectDSHProfile(cfg, baseEnv)
	if status.OK() {
		return false, nil
	}
	bundle := resolveDSHProfileBundle(cfg)
	if status.AutoFixable() && bundle.Path != "" {
		installCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), harnessDSHProfileInstallWait)
		defer cancel()
		if err := installDSHProfileBundle(installCtx, cfg, binPath, bundle.Path, baseEnv); err != nil {
			var pnpmErr *dshPnpmMissingError
			if errors.As(err, &pnpmErr) {
				return false, pnpmErr
			}
			return false, fmt.Errorf("%s；自动安装 DSH profile bundle 失败：%s", dshProfileGuidance(cfg, status), redactHarnessError(err.Error()))
		}
		status = inspectDSHProfile(cfg, baseEnv)
		if status.OK() {
			return true, nil
		}
		return false, fmt.Errorf("%s；自动安装 DSH profile bundle 后仍未得到合法 profile：%s", dshProfileGuidance(cfg, status), status.Reason)
	}
	return false, errors.New(dshProfileGuidance(cfg, status))
}
