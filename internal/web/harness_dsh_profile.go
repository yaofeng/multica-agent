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
	harnessDSHProfileBundleEnv    = "MULTICA_DSH_PROFILE_BUNDLE"
	harnessDSHLegacyProfileBundle = "dsh-profile-multica"
	harnessDSHProfileInstallWait  = 2 * time.Minute

	dshProfileStateOK             = "ok"
	dshProfileStateMissing        = "missing"
	dshProfileStateInvalid        = "invalid"
	dshProfileStateLegacy         = "legacy"
	dshProfileStateRuntimeMissing = "runtime_missing"
)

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
	switch status.State {
	case dshProfileStateMissing:
		return fmt.Sprintf("缺少 DSH profile：未找到 %s。请先安装 %s bundle（例如 `dsh plugin --profile %s add <dsh-runtime.tgz>`），或将本地 bundle 路径设置为 %s=<tgz> 后重试自动安装。",
			manifest, harnessDSHPluginPackage, harnessDSHProbeProfile, harnessDSHProfileBundleEnv)
	case dshProfileStateInvalid:
		return fmt.Sprintf("DSH profile 不合法（%s）：%s。请确保 %s/dsh.profile.bundles 包含 %s，且该 bundle 已安装到 profile；仅写 dependencies 不会加载运行时。",
			dir, status.Reason, filepath.Join(dir, "package.json"), harnessDSHPluginPackage)
	case dshProfileStateLegacy:
		return fmt.Sprintf("DSH profile 需要手动迁移（%s）：%s。请备份 profile，从 https://github.com/multica-ai/dsh-multica-runtime 构建兼容的 %s bundle 并用 `dsh plugin --profile %s add <bundle.tgz>` 安装，然后将 dsh.profile.bundles 改为加载 %s（仅写 dependencies 不会加载运行时）。",
			dir, status.Reason, harnessDSHPluginPackage, harnessDSHProbeProfile, harnessDSHPluginPackage)
	case dshProfileStateRuntimeMissing:
		return fmt.Sprintf("DSH profile 缺少运行时（%s）：%s。请安装 %s bundle（例如 `dsh plugin --profile %s add <dsh-runtime.tgz>`），或设置 %s=<tgz> 后重试自动安装。",
			dir, status.Reason, harnessDSHPluginPackage, harnessDSHProbeProfile, harnessDSHProfileBundleEnv)
	}
	return ""
}

// Test seam for installing the configured DSH runtime bundle into a profile.
var harnessDSHProfileBundleInstall = defaultDSHProfileBundleInstall

func configuredDSHProfileBundle(cfg Config) string {
	cfg = cfg.withDefaults()
	return strings.TrimSpace(cfg.Env(harnessDSHProfileBundleEnv))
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

func defaultDSHProfileBundleInstall(ctx context.Context, cfg Config, binPath, bundlePath string, baseEnv []string) error {
	cfg = cfg.withDefaults()
	if strings.TrimSpace(binPath) == "" {
		return errors.New("DSH 可执行文件不存在，无法安装 profile bundle")
	}
	env := harnessProbeEnvironment(cfg, baseEnv)
	env = append(env, "npm_config_update_notifier=false", "npm_config_fund=false", "npm_config_audit=false")
	cmd := exec.CommandContext(ctx, binPath, "plugin", "--profile", harnessDSHProbeProfile, "add", bundlePath)
	cmd.Env = env
	output, err := cmd.CombinedOutput()
	if err != nil {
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
		return errors.New("未配置 " + harnessDSHProfileBundleEnv)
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
// repairable profile problem is found and MULTICA_DSH_PROFILE_BUNDLE points at
// a local bundle, it installs the bundle once and re-checks the manifest.
func ensureDSHProfileReady(ctx context.Context, cfg Config, binPath string, baseEnv []string) (bool, error) {
	status := inspectDSHProfile(cfg, baseEnv)
	if status.OK() {
		return false, nil
	}
	bundle := configuredDSHProfileBundle(cfg)
	if status.AutoFixable() && bundle != "" {
		installCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), harnessDSHProfileInstallWait)
		defer cancel()
		if err := installDSHProfileBundle(installCtx, cfg, binPath, bundle, baseEnv); err != nil {
			return false, fmt.Errorf("%s；自动安装 %s 失败：%s", dshProfileGuidance(cfg, status), harnessDSHProfileBundleEnv, redactHarnessError(err.Error()))
		}
		status = inspectDSHProfile(cfg, baseEnv)
		if status.OK() {
			return true, nil
		}
		return false, fmt.Errorf("%s；自动安装 %s 后仍未得到合法 profile：%s", dshProfileGuidance(cfg, status), harnessDSHProfileBundleEnv, status.Reason)
	}
	return false, errors.New(dshProfileGuidance(cfg, status))
}
