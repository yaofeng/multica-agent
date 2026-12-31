package web

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	harnessDepStateOK          = "ok"
	harnessDepStateMissing     = "missing"
	harnessDepStateUnavailable = "unavailable"
	harnessDepStatePending     = "pending"

	harnessNpmBundleEnv             = "MULTICA_NPM_BUNDLE"
	harnessPnpmBundleEnv            = "MULTICA_PNPM_BUNDLE"
	harnessDependencyBundleDirName  = "deps"
	harnessDependencyBundleNpmName  = "npm.tgz"
	harnessDependencyBundlePnpmName = "pnpm.tgz"
	harnessDependencySourceEnv      = "env"
	harnessDependencySourceData     = "bundled"

	harnessDependencyBundleMaxBytes  = 64 << 20
	harnessDependencyExtractMaxBytes = 256 << 20
	harnessDependencyProbeTimeout    = 10 * time.Second
	harnessDependencyRepairProbeWait = 90 * time.Second
	harnessDependencyCorepackWait    = 90 * time.Second
	harnessDependencyNpmInstallWait  = 120 * time.Second
	harnessDependencyRepairTotalWait = 4 * time.Minute
	// The HTTP handler keeps the connection writable long enough to return the
	// final JSON report after the 4-minute repair budget expires.
	harnessDependencyRepairResponseWait = harnessDependencyRepairTotalWait + 30*time.Second
)

// HarnessDependencyView is the network-free npm/pnpm/node dependency status
// shown on the Harness page and returned by the API. Existing binaries are
// probed with --version so an executable that exists but is broken (for
// example a dangling corepack shim) is reported as unavailable instead of
// being mistaken for a working package manager.
type HarnessDependencyView struct {
	Name       string `json:"name"`
	Required   bool   `json:"required"`
	State      string `json:"state"`
	Available  bool   `json:"available"`
	Pending    bool   `json:"pending,omitempty"`
	Path       string `json:"path,omitempty"`
	Display    string `json:"display,omitempty"`
	Version    string `json:"version,omitempty"`
	Detail     string `json:"detail,omitempty"`
	RepairHint string `json:"repair_hint,omitempty"`
}

func (v HarnessDependencyView) Label() string {
	switch v.Name {
	case "node":
		return "Node"
	case "npm":
		return "npm"
	case "pnpm":
		return "pnpm"
	case "corepack":
		return "corepack（可选）"
	default:
		return v.Name
	}
}

func (v HarnessDependencyView) StateLabel() string {
	if v.Pending || v.State == harnessDepStatePending {
		return "加载中…"
	}
	switch v.State {
	case harnessDepStateOK:
		return "可用"
	case harnessDepStateMissing:
		return "未检测到"
	case harnessDepStateUnavailable:
		return "不可用"
	default:
		return v.State
	}
}

func (v HarnessDependencyView) Tone() string {
	if v.Pending || v.State == harnessDepStatePending {
		return "muted"
	}
	if v.Available {
		return "ok"
	}
	return "warn"
}

func (v HarnessDependencyView) StatusText() string {
	if v.Pending || v.State == harnessDepStatePending {
		return "加载中…"
	}
	if !v.Available {
		return v.StateLabel()
	}
	if v.Version != "" {
		return "可用 · " + v.Version
	}
	return "可用"
}

// HarnessDependencyRepairResult reports what one dependency repair attempt
// changed. Strategy is "existing" when nothing was needed and otherwise the
// successful path ("bundled", "corepack", "npm", "node-npm").
type HarnessDependencyRepairResult struct {
	Name       string                 `json:"name"`
	OK         bool                   `json:"ok"`
	Changed    bool                   `json:"changed"`
	Strategy   string                 `json:"strategy,omitempty"`
	Detail     string                 `json:"detail,omitempty"`
	Attempts   []string               `json:"attempts,omitempty"`
	Dependency *HarnessDependencyView `json:"dependency,omitempty"`
}

// HarnessDependencyRepairReport is returned by POST /api/harness/deps/repair.
type HarnessDependencyRepairReport struct {
	OK           bool                            `json:"ok"`
	Changed      bool                            `json:"changed"`
	Message      string                          `json:"message"`
	Results      []HarnessDependencyRepairResult `json:"results"`
	Dependencies []HarnessDependencyView         `json:"dependencies"`
}

func harnessDependencyNames() []string {
	return []string{"node", "npm", "pnpm", "corepack"}
}

func harnessDependencyNameValid(name string) bool {
	return name == "npm" || name == "pnpm"
}

func normalizeHarnessDependencyRepairTools(names []string) []string {
	wanted := map[string]bool{}
	for _, name := range names {
		name = strings.ToLower(strings.TrimSpace(name))
		if harnessDependencyNameValid(name) {
			wanted[name] = true
		}
	}
	if len(wanted) == 0 {
		wanted["npm"] = true
		wanted["pnpm"] = true
	}
	out := make([]string, 0, 2)
	// Repair npm first: the pnpm fallback can reuse a freshly repaired npm.
	if wanted["npm"] {
		out = append(out, "npm")
	}
	if wanted["pnpm"] {
		out = append(out, "pnpm")
	}
	return out
}

func probeHarnessDependency(cfg Config, baseEnv []string, name string) HarnessDependencyView {
	cfg = cfg.withDefaults()
	view := HarnessDependencyView{Name: name, Required: name != "corepack"}
	resolved := harnessLookPathForEnv(cfg, baseEnv, name)
	if resolved == "" {
		view.State = harnessDepStateMissing
		view.Detail = fmt.Sprintf("未在 Harness PATH 中检测到 %s", name)
		return view
	}
	// Run the probe through harnessDependencyEnvironment so shims such as
	// corepack's pnpm entry still see HOME/COREPACK_HOME and can use their
	// pre-cached package instead of attempting a network download.
	probe := probeDependencyPathDirectContext(context.Background(), cfg, baseEnv, name, resolved, harnessDependencyProbeTimeout)
	probe.Required = view.Required
	return probe
}

// probeDependencyPathDirect verifies a specific executable path with the same
// HOME/PATH environment used by repair commands. It is used after a repair
// strategy instead of relying on the possibly stale harness lookup.
func probeDependencyPathDirect(cfg Config, baseEnv []string, name, executable string, timeout time.Duration) HarnessDependencyView {
	return probeDependencyPathDirectContext(context.Background(), cfg, baseEnv, name, executable, timeout)
}

func probeDependencyPathDirectContext(parent context.Context, cfg Config, baseEnv []string, name, executable string, timeout time.Duration) HarnessDependencyView {
	cfg = cfg.withDefaults()
	if parent == nil {
		parent = context.Background()
	}
	view := HarnessDependencyView{Name: name, Required: name != "corepack"}
	if strings.TrimSpace(executable) == "" {
		view.State = harnessDepStateMissing
		view.Detail = fmt.Sprintf("未找到 %s 的可执行入口", name)
		return view
	}
	view.Path = executable
	view.Display = harnessDisplayPath(executable, cfg.Home)
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, "--version")
	cmd.Env = harnessDependencyEnvironment(cfg, baseEnv)
	output, err := cmd.CombinedOutput()
	if err != nil {
		view.State = harnessDepStateUnavailable
		detail := redactHarnessError(strings.TrimSpace(string(output)))
		if detail == "" {
			detail = redactHarnessError(err.Error())
		}
		view.Detail = fmt.Sprintf("检测到 %s，但 --version 执行失败：%s", view.Display, detail)
		return view
	}
	view.State = harnessDepStateOK
	view.Available = true
	view.Version = extractHarnessVersion(string(output))
	if view.Version == "" {
		view.Detail = "--version 未返回可解析的版本号，但命令执行成功"
	}
	return view
}

func verifyHarnessDependencyDirect(cfg Config, baseEnv []string, name string, timeout time.Duration) HarnessDependencyView {
	return verifyHarnessDependencyDirectContext(context.Background(), cfg, baseEnv, name, timeout)
}

func verifyHarnessDependencyDirectContext(parent context.Context, cfg Config, baseEnv []string, name string, timeout time.Duration) HarnessDependencyView {
	cfg = cfg.withDefaults()
	resolved := harnessLookPathForEnv(cfg, baseEnv, name)
	if resolved == "" {
		view := HarnessDependencyView{Name: name, Required: name != "corepack", State: harnessDepStateMissing}
		view.Detail = fmt.Sprintf("未在 Harness PATH 中检测到 %s", name)
		return view
	}
	return probeDependencyPathDirectContext(parent, cfg, baseEnv, name, resolved, timeout)
}

func pendingHarnessDependencyViews() []HarnessDependencyView {
	names := harnessDependencyNames()
	views := make([]HarnessDependencyView, 0, len(names))
	for _, name := range names {
		views = append(views, HarnessDependencyView{
			Name:     name,
			Required: name != "corepack",
			State:    harnessDepStatePending,
			Pending:  true,
		})
	}
	return views
}

func harnessDependencyViews(cfg Config, baseEnv []string) []HarnessDependencyView {
	cfg = cfg.withDefaults()
	names := harnessDependencyNames()
	views := make([]HarnessDependencyView, len(names))
	var wait sync.WaitGroup
	for index, name := range names {
		index, name := index, name
		wait.Add(1)
		go func() {
			defer wait.Done()
			views[index] = probeHarnessDependency(cfg, baseEnv, name)
		}()
	}
	wait.Wait()
	states := make(map[string]HarnessDependencyView, len(views))
	for _, view := range views {
		states[view.Name] = view
	}
	for i := range views {
		views[i].RepairHint = dependencyRepairHint(cfg, views[i], states)
	}
	return views
}

func dependencyRepairHint(cfg Config, view HarnessDependencyView, states map[string]HarnessDependencyView) string {
	if view.Available {
		return ""
	}
	switch view.Name {
	case "node":
		return "自动修复不内置 Node；请安装 Node 24+，或将现有 Node 的 bin 目录加入 ~/.config/multica-web/env 的 PATH 后重启 Web。"
	case "corepack":
		return ""
	}
	node := states["node"]
	if !node.Available {
		return "需先有可用的 Node；自动修复不会安装 Node，请安装 Node 24+ 或配置 PATH。"
	}
	bundle := resolveHarnessDependencyBundle(cfg, view.Name)
	if bundle.Path != "" {
		if harnessDependencyBundleFileExists(bundle.Path) {
			return fmt.Sprintf("可离线使用本地 %s 离线包自动修复（%s）。", view.Name, harnessDisplayPath(bundle.Path, cfg.Home))
		}
		if bundle.Configured {
			return fmt.Sprintf("环境变量指定的离线包不存在（%s）；请修正路径或移除配置后重试。", harnessDisplayPath(bundle.Path, cfg.Home))
		}
	}
	switch view.Name {
	case "npm":
		if cliPath, err := nodeBundledNpmCLIPath(node.Path); err == nil && cliPath != "" {
			return "可从 Node 自带的 npm-cli.js 自动修复，无需 root。"
		}
		return "可通过 MULTICA_NPM_BUNDLE 指定离线 npm 包，或手动将 npm 的 bin 目录加入 ~/.config/multica-web/env 的 PATH。"
	case "pnpm":
		if corepack := states["corepack"]; corepack.Available {
			return "可通过 corepack 自动修复（离线时需已有 corepack 缓存）。"
		}
		if npm := states["npm"]; npm.Available {
			return "可通过已有 npm 自动安装 pnpm（需网络或 npm 缓存）。"
		}
		return "可通过 MULTICA_PNPM_BUNDLE 指定离线 pnpm 包，或手动将 pnpm 的 bin 目录加入 ~/.config/multica-web/env 的 PATH。"
	}
	return ""
}

type harnessDependencyBundleResolution struct {
	Path       string
	Source     string
	Configured bool
}

func harnessDependencyBundleEnvName(name string) string {
	switch name {
	case "npm":
		return harnessNpmBundleEnv
	case "pnpm":
		return harnessPnpmBundleEnv
	default:
		return ""
	}
}

func defaultHarnessDependencyBundlePath(cfg Config, name string) string {
	cfg = cfg.withDefaults()
	if strings.TrimSpace(cfg.DataDir) == "" {
		return ""
	}
	fileName := harnessDependencyBundleNpmName
	if name == "pnpm" {
		fileName = harnessDependencyBundlePnpmName
	}
	return filepath.Join(cfg.DataDir, harnessDependencyBundleDirName, fileName)
}

func harnessDependencyBundleFileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func harnessDependencyBundleEnvValue(cfg Config, envName string) (string, bool) {
	if envName == "" {
		return "", false
	}
	if value := strings.TrimSpace(cfg.Env(envName)); value != "" {
		return value, true
	}
	for _, entry := range cfg.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if ok && name == envName {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

// resolveHarnessDependencyBundle mirrors DSH bundle resolution: an explicit
// MULTICA_NPM_BUNDLE/MULTICA_PNPM_BUNDLE always wins (including an explicit
// empty value that disables the bundled dependency); otherwise standalone
// installs use the stable data-dir copy installed by install-standalone.sh.
func resolveHarnessDependencyBundle(cfg Config, name string) harnessDependencyBundleResolution {
	cfg = cfg.withDefaults()
	envName := harnessDependencyBundleEnvName(name)
	if envName == "" {
		return harnessDependencyBundleResolution{}
	}
	if bundle, explicit := harnessDependencyBundleEnvValue(cfg, envName); explicit {
		return harnessDependencyBundleResolution{Path: bundle, Source: harnessDependencySourceEnv, Configured: true}
	}
	bundled := defaultHarnessDependencyBundlePath(cfg, name)
	if harnessDependencyBundleFileExists(bundled) {
		return harnessDependencyBundleResolution{Path: bundled, Source: harnessDependencySourceData}
	}
	return harnessDependencyBundleResolution{}
}

// ---- Repair -----------------------------------------------------------------

func harnessDependencyEnvironment(cfg Config, baseEnv []string) []string {
	cfg = cfg.withDefaults()
	if baseEnv == nil {
		baseEnv = cfg.Environ()
	}
	env := append([]string(nil), baseEnv...)
	if strings.TrimSpace(environmentValue(env, "HOME")) == "" && cfg.Home != "" {
		env = append(env, "HOME="+cfg.Home)
	}
	pathValue := harnessPathForDefaults(cfg, baseEnv)
	env = filterEnvironment(env, map[string]bool{"PATH": true})
	env = append(env,
		"PATH="+pathValue,
		"LC_ALL=C",
		"LANG=C",
		"COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
		"npm_config_update_notifier=false",
		"npm_config_fund=false",
		"npm_config_audit=false",
	)
	return env
}

func runHarnessDependencyCommand(ctx context.Context, cfg Config, baseEnv []string, binary string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = harnessDependencyEnvironment(cfg, baseEnv)
	output, err := cmd.CombinedOutput()
	detail := redactHarnessError(strings.TrimSpace(string(output)))
	if err != nil {
		if detail == "" {
			detail = redactHarnessError(err.Error())
		}
		return "", errors.New(detail)
	}
	return string(output), nil
}

func nodeBundledNpmCLIPath(nodePath string) (string, error) {
	if strings.TrimSpace(nodePath) == "" {
		return "", errors.New("未找到 node 路径")
	}
	realNode := resolveExecutable(nodePath)
	prefix := filepath.Dir(filepath.Dir(realNode))
	candidates := []string{
		filepath.Join(prefix, "lib", "node_modules", "npm", "bin", "npm-cli.js"),
		filepath.Join(prefix, "libexec", "node_modules", "npm", "bin", "npm-cli.js"),
		filepath.Join(prefix, "node_modules", "npm", "bin", "npm-cli.js"),
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() {
			abs, absErr := filepath.Abs(candidate)
			if absErr != nil {
				abs = candidate
			}
			return abs, nil
		}
	}
	return "", errors.New("Node 安装目录中未找到自带的 npm-cli.js")
}

func shellSingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

func writeHarnessExecutable(cfg Config, name, content string) (string, error) {
	cfg = cfg.withDefaults()
	binDir := harnessBinDir(cfg)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return "", err
	}
	dest := filepath.Join(binDir, name)
	tmp, err := os.CreateTemp(binDir, "."+name+".deps-tmp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpName) }
	if _, err := tmp.WriteString(content); err != nil {
		cleanup()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	if info, statErr := os.Lstat(dest); statErr == nil && info.IsDir() {
		_ = os.Remove(tmpName)
		return "", fmt.Errorf("%s 是目录，无法写入依赖入口", dest)
	}
	if err := os.Rename(tmpName, dest); err != nil {
		_ = os.Remove(tmpName)
		return "", err
	}
	return dest, nil
}

func linkHarnessNodeScript(cfg Config, name, nodePath, scriptPath string) error {
	content := "#!/bin/sh\nexec " + shellSingleQuote(nodePath) + " " + shellSingleQuote(scriptPath) + " \"$@\"\n"
	_, err := writeHarnessExecutable(cfg, name, content)
	return err
}

func copyHarnessExecutable(src, dest string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dest)
		return err
	}
	return out.Close()
}

func repairPnpmViaCorepack(ctx context.Context, cfg Config, baseEnv []string, corepackPath string) error {
	cfg = cfg.withDefaults()
	binDir := harnessBinDir(cfg)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(binDir, ".corepack-pnpm-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)
	enableCtx, cancel := context.WithTimeout(ctx, harnessDependencyCorepackWait)
	defer cancel()
	if _, err := runHarnessDependencyCommand(enableCtx, cfg, baseEnv, corepackPath, "enable", "--install-directory", tmpDir, "pnpm"); err != nil {
		return fmt.Errorf("corepack enable 失败：%v", err)
	}
	shim := filepath.Join(tmpDir, "pnpm")
	shimInfo, statErr := os.Lstat(shim)
	if statErr != nil || (shimInfo.IsDir()) {
		return errors.New("corepack enable 未生成 pnpm 入口")
	}
	if dep := probeDependencyPathDirectContext(ctx, cfg, baseEnv, "pnpm", shim, harnessDependencyRepairProbeWait); !dep.Available {
		return fmt.Errorf("corepack pnpm 入口不可用：%s", dep.Detail)
	}
	// corepack enable creates relative symlinks that only resolve while the
	// shim stays in its install directory. Resolve the real target first and
	// either link to it from the Harness bin dir or copy a regular shim; never
	// rename a relative symlink across directory levels (that leaves a
	// dangling bin/pnpm).
	resolved, err := filepath.EvalSymlinks(shim)
	if err != nil {
		return fmt.Errorf("corepack pnpm 入口无法解析：%v", err)
	}
	resolvedAbs, absErr := filepath.Abs(resolved)
	if absErr != nil {
		resolvedAbs = resolved
	}
	targetInfo, targetErr := os.Stat(resolvedAbs)
	if targetErr != nil || targetInfo.IsDir() {
		return errors.New("corepack pnpm 入口目标不是可执行文件")
	}
	insideTmp := false
	if rel, relErr := filepath.Rel(tmpDir, resolvedAbs); relErr == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) && !filepath.IsAbs(rel) {
		insideTmp = true
	}
	tmpDest, err := os.CreateTemp(binDir, ".pnpm.corepack-stage-*")
	if err != nil {
		return err
	}
	tmpDestName := tmpDest.Name()
	_ = tmpDest.Close()
	_ = os.Remove(tmpDestName)
	stageCleaned := false
	defer func() {
		if !stageCleaned {
			_ = os.Remove(tmpDestName)
		}
	}()
	if shimInfo.Mode()&os.ModeSymlink != 0 && !insideTmp {
		relTarget, relErr := filepath.Rel(binDir, resolvedAbs)
		if relErr != nil {
			relTarget = resolvedAbs
		}
		if err := os.Symlink(relTarget, tmpDestName); err != nil {
			return err
		}
	} else {
		if err := copyHarnessExecutable(resolvedAbs, tmpDestName); err != nil {
			return err
		}
		if err := os.Chmod(tmpDestName, 0o755); err != nil {
			return err
		}
	}
	dest := filepath.Join(binDir, "pnpm")
	if info, statErr := os.Lstat(dest); statErr == nil && info.IsDir() {
		return fmt.Errorf("%s 是目录，无法写入 pnpm 入口", dest)
	}
	backupPath := ""
	if _, statErr := os.Lstat(dest); statErr == nil {
		backup, backupErr := os.CreateTemp(binDir, ".pnpm.corepack-backup-*")
		if backupErr != nil {
			return backupErr
		}
		backupPath = backup.Name()
		_ = backup.Close()
		_ = os.Remove(backupPath)
		if err := os.Rename(dest, backupPath); err != nil {
			return err
		}
	}
	if err := os.Rename(tmpDestName, dest); err != nil {
		if backupPath != "" {
			_ = os.Rename(backupPath, dest)
		}
		return err
	}
	stageCleaned = true
	if dep := probeDependencyPathDirectContext(ctx, cfg, baseEnv, "pnpm", dest, harnessDependencyRepairProbeWait); !dep.Available {
		_ = os.Remove(dest)
		if backupPath != "" {
			_ = os.Rename(backupPath, dest)
		}
		return fmt.Errorf("corepack pnpm 入口校验失败：%s", dep.Detail)
	}
	if backupPath != "" {
		_ = os.Remove(backupPath)
	}
	return nil
}

func installPnpmViaNpm(ctx context.Context, cfg Config, baseEnv []string, npmPath string) error {
	cfg = cfg.withDefaults()
	args := []string{
		"install", "--global", "--prefix", cfg.HarnessDir,
		"--no-audit", "--no-fund", "--loglevel=error",
	}
	if strings.TrimSpace(cfg.HarnessRegistry) != "" {
		args = append(args, "--registry", strings.TrimRight(cfg.HarnessRegistry, "/"))
	}
	args = append(args, "pnpm")
	installCtx, cancel := context.WithTimeout(ctx, harnessDependencyNpmInstallWait)
	defer cancel()
	if _, err := runHarnessDependencyCommand(installCtx, cfg, baseEnv, npmPath, args...); err != nil {
		return fmt.Errorf("npm 安装 pnpm 失败：%v", err)
	}
	return nil
}

func readDependencyPackageManifest(dir, expectedName string) (version, binRel string, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
	if err != nil {
		return "", "", fmt.Errorf("离线包缺少 package/package.json：%v", err)
	}
	var doc struct {
		Name    string          `json:"name"`
		Version string          `json:"version"`
		Bin     json.RawMessage `json:"bin"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", "", fmt.Errorf("离线包包名清单无法解析：%v", err)
	}
	if strings.TrimSpace(doc.Name) != expectedName {
		return "", "", fmt.Errorf("离线包 package.json 包名是 %q，需要 %q", doc.Name, expectedName)
	}
	var binMap map[string]string
	var binStr string
	if len(doc.Bin) > 0 {
		if err := json.Unmarshal(doc.Bin, &binStr); err != nil {
			if mapErr := json.Unmarshal(doc.Bin, &binMap); mapErr != nil {
				return "", "", errors.New("离线包 package.json 的 bin 字段无法解析")
			}
		}
	}
	spec := strings.TrimSpace(binStr)
	if spec == "" && binMap != nil {
		spec = strings.TrimSpace(binMap[expectedName])
	}
	if spec == "" {
		return "", "", fmt.Errorf("离线包 package.json 未声明 %s 可执行入口", expectedName)
	}
	if strings.HasPrefix(spec, "/") || strings.HasPrefix(spec, "\\") {
		return "", "", errors.New("离线包声明的可执行入口路径无效")
	}
	spec = filepath.FromSlash(strings.TrimPrefix(spec, "./"))
	clean := filepath.Clean(spec)
	if clean == "." || filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(os.PathSeparator)) {
		return "", "", errors.New("离线包声明的可执行入口路径无效")
	}
	absolute := filepath.Join(dir, clean)
	relative, relErr := filepath.Rel(dir, absolute)
	if relErr != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(os.PathSeparator)) {
		return "", "", errors.New("离线包声明的可执行入口越界")
	}
	info, statErr := os.Stat(absolute)
	if statErr != nil || info.IsDir() {
		return "", "", fmt.Errorf("离线包声明的可执行入口不存在：%s", clean)
	}
	if err := os.Chmod(absolute, 0o755); err != nil {
		return "", "", err
	}
	return strings.TrimSpace(doc.Version), clean, nil
}

func extractDependencyTarball(dest string, src io.Reader) error {
	gz, err := gzip.NewReader(src)
	if err != nil {
		return fmt.Errorf("离线包不是有效的 tar.gz：%v", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var total int64
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("读取离线包失败：%v", err)
		}
		name := filepath.ToSlash(header.Name)
		for strings.HasPrefix(name, "./") {
			name = strings.TrimPrefix(name, "./")
		}
		if name == "" || strings.HasPrefix(name, "/") {
			continue
		}
		clean := path.Clean(name)
		if clean == ".." || strings.HasPrefix(clean, "../") {
			return errors.New("离线包包含越界路径")
		}
		if clean != "package" && !strings.HasPrefix(clean, "package/") {
			continue
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(clean, "package"), "/")
		if rel == "" {
			continue
		}
		target := filepath.Join(dest, filepath.FromSlash(rel))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case tar.TypeReg, tar.TypeRegA:
		default:
			continue
		}
		if header.Size < 0 || header.Size > harnessDependencyExtractMaxBytes || total+header.Size > harnessDependencyExtractMaxBytes {
			return errors.New("离线包解压后体积超出限制")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if header.Mode&0o111 != 0 {
			mode = 0o755
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		written, copyErr := io.CopyN(out, tr, header.Size)
		closeErr := out.Close()
		if copyErr != nil || closeErr != nil || written != header.Size {
			_ = os.Remove(target)
			if copyErr != nil {
				return copyErr
			}
			if closeErr != nil {
				return closeErr
			}
			return errors.New("离线包文件内容不完整")
		}
		total += written
	}
	return nil
}

// installHarnessDependencyFromBundle extracts a packed npm/pnpm package tgz
// directly into the user-writable Harness prefix and points bin/<name> at its
// declared executable. It needs neither root nor a working npm/pkg manager and
// never accesses the network, which makes it the primary offline repair path.
func installHarnessDependencyFromBundle(cfg Config, name, bundlePath string) error {
	cfg = cfg.withDefaults()
	if !harnessDependencyNameValid(name) {
		return fmt.Errorf("不支持的依赖名：%s", name)
	}
	info, err := os.Stat(bundlePath)
	if err != nil {
		return fmt.Errorf("离线依赖包不存在：%v", err)
	}
	if info.IsDir() {
		return errors.New("离线依赖包不能是目录")
	}
	if info.Size() > harnessDependencyBundleMaxBytes {
		return fmt.Errorf("离线依赖包过大（上限 %d MB）", harnessDependencyBundleMaxBytes>>20)
	}
	file, err := os.Open(bundlePath)
	if err != nil {
		return err
	}
	defer file.Close()

	libDir := filepath.Join(cfg.HarnessDir, "lib")
	if err := os.MkdirAll(libDir, 0o755); err != nil {
		return err
	}
	tmpDir, err := os.MkdirTemp(libDir, ".deps-"+name+"-*")
	if err != nil {
		return err
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	if err := extractDependencyTarball(tmpDir, file); err != nil {
		return err
	}
	packageVersion, binRel, err := readDependencyPackageManifest(tmpDir, name)
	if err != nil {
		return err
	}
	_ = packageVersion

	moduleDir := filepath.Join(libDir, "node_modules")
	if err := os.MkdirAll(moduleDir, 0o755); err != nil {
		return err
	}
	targetDir := filepath.Join(moduleDir, name)
	backupDir := ""
	if _, statErr := os.Lstat(targetDir); statErr == nil {
		backup, backupErr := os.MkdirTemp(moduleDir, ".old-"+name+"-*")
		if backupErr != nil {
			return backupErr
		}
		_ = os.Remove(backup)
		if renameErr := os.Rename(targetDir, backup); renameErr != nil {
			return renameErr
		}
		backupDir = backup
	}
	if err := os.Rename(tmpDir, targetDir); err != nil {
		if backupDir != "" {
			_ = os.Rename(backupDir, targetDir)
		}
		return err
	}
	installed = true
	if backupDir != "" {
		_ = os.RemoveAll(backupDir)
	}

	binDir := harnessBinDir(cfg)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	linkPath := filepath.Join(binDir, name)
	destReal := filepath.Join(targetDir, binRel)
	relTarget, relErr := filepath.Rel(binDir, destReal)
	if relErr != nil {
		return relErr
	}
	tmpLink, err := os.CreateTemp(binDir, "."+name+".deps-link-*")
	if err != nil {
		return err
	}
	tmpLinkName := tmpLink.Name()
	_ = tmpLink.Close()
	_ = os.Remove(tmpLinkName)
	if err := os.Symlink(relTarget, tmpLinkName); err != nil {
		return err
	}
	if existing, statErr := os.Lstat(linkPath); statErr == nil && existing.IsDir() {
		_ = os.Remove(tmpLinkName)
		return fmt.Errorf("%s 是目录，无法写入依赖入口", linkPath)
	}
	if err := os.Rename(tmpLinkName, linkPath); err != nil {
		_ = os.Remove(tmpLinkName)
		return err
	}
	return nil
}

func repairOneHarnessDependency(ctx context.Context, cfg Config, baseEnv []string, name string, states map[string]HarnessDependencyView) (HarnessDependencyView, bool, string, string, []string) {
	attempts := make([]string, 0, 4)
	addAttempt := func(format string, args ...any) {
		attempts = append(attempts, fmt.Sprintf(format, args...))
	}

	// 1. Bundled/configured offline package: no root, no network, no npm needed.
	bundle := resolveHarnessDependencyBundle(cfg, name)
	envName := harnessDependencyBundleEnvName(name)
	if bundle.Configured && bundle.Path == "" {
		addAttempt("离线依赖包：%s 已显式设为空值，跳过内置离线包", envName)
	} else if bundle.Path != "" {
		if !harnessDependencyBundleFileExists(bundle.Path) {
			addAttempt("离线依赖包（%s=%s）：文件不存在", envName, harnessDisplayPath(bundle.Path, cfg.Home))
		} else if err := installHarnessDependencyFromBundle(cfg, name, bundle.Path); err != nil {
			addAttempt("离线依赖包（%s）：%s", harnessDisplayPath(bundle.Path, cfg.Home), redactHarnessError(err.Error()))
		} else if dep := verifyHarnessDependencyDirectContext(ctx, cfg, baseEnv, name, harnessDependencyRepairProbeWait); dep.Available {
			return dep, true, "bundled",
				fmt.Sprintf("已通过离线依赖包修复 %s（版本 %s，%s）", name, firstNonEmpty(dep.Version, "未知"), harnessDisplayPath(bundle.Path, cfg.Home)),
				attempts
		} else {
			addAttempt("离线依赖包（%s）：已解压但 %s 仍不可用：%s", harnessDisplayPath(bundle.Path, cfg.Home), name, dep.Detail)
		}
	}

	switch name {
	case "npm":
		// Node distributions normally ship npm-cli.js; reuse it without network.
		if node := states["node"]; node.Available {
			if cliPath, err := nodeBundledNpmCLIPath(node.Path); err != nil {
				addAttempt("Node 自带 npm：%v", err)
			} else if err := linkHarnessNodeScript(cfg, "npm", node.Path, cliPath); err != nil {
				addAttempt("Node 自带 npm（%s）：%s", harnessDisplayPath(cliPath, cfg.Home), redactHarnessError(err.Error()))
			} else if dep := verifyHarnessDependencyDirectContext(ctx, cfg, baseEnv, "npm", harnessDependencyRepairProbeWait); dep.Available {
				return dep, true, "node-npm",
					fmt.Sprintf("已复用 Node 自带的 npm-cli.js 修复 npm（版本 %s）", firstNonEmpty(dep.Version, "未知")),
					attempts
			} else {
				addAttempt("Node 自带 npm：入口已创建但 npm 仍不可用：%s", dep.Detail)
			}
		}
	case "pnpm":
		// Prefer corepack when present, then an existing npm install into the
		// user-writable Harness prefix (never sudo/global system prefix).
		if corepack := states["corepack"]; corepack.Available {
			if err := repairPnpmViaCorepack(ctx, cfg, baseEnv, corepack.Path); err != nil {
				addAttempt("corepack：%s", redactHarnessError(err.Error()))
			} else if dep := verifyHarnessDependencyDirectContext(ctx, cfg, baseEnv, "pnpm", harnessDependencyRepairProbeWait); dep.Available {
				return dep, true, "corepack",
					fmt.Sprintf("已通过 corepack 修复 pnpm（版本 %s）", firstNonEmpty(dep.Version, "未知")),
					attempts
			} else {
				addAttempt("corepack：入口已创建但 pnpm 仍不可用：%s", dep.Detail)
			}
		}
		if npm := states["npm"]; npm.Available {
			if err := installPnpmViaNpm(ctx, cfg, baseEnv, npm.Path); err != nil {
				addAttempt("npm 自动安装：%s", redactHarnessError(err.Error()))
			} else if dep := verifyHarnessDependencyDirectContext(ctx, cfg, baseEnv, "pnpm", harnessDependencyRepairProbeWait); dep.Available {
				return dep, true, "npm",
					fmt.Sprintf("已通过已有 npm 安装 pnpm（版本 %s）", firstNonEmpty(dep.Version, "未知")),
					attempts
			} else {
				addAttempt("npm 自动安装：pnpm 仍不可用：%s", dep.Detail)
			}
		}
	}

	dep := verifyHarnessDependencyDirectContext(ctx, cfg, baseEnv, name, harnessDependencyProbeTimeout)
	if dep.State == "" {
		dep.State = harnessDepStateMissing
	}
	dep.Required = true
	if dep.Display == "" {
		dep.Display = ""
	}
	attemptText := "未找到可用的自动修复来源"
	if len(attempts) > 0 {
		// Keep failing command output bounded, but append the manual fallback
		// guidance after truncation so it is never cut off by long npm stacks.
		attemptText = redactHarnessError(strings.Join(attempts, "；"))
	}
	detail := fmt.Sprintf("自动修复 %s 失败：%s。可手动将 %s 的 bin 目录加入 ~/.config/multica-web/env 的 PATH，或配置 %s 指向离线 tgz 后重试。",
		name, attemptText, name, envName)
	return dep, false, "", sanitizeHarnessError(detail), attempts
}

func repairHarnessDependencies(ctx context.Context, cfg Config, baseEnv []string, names []string) HarnessDependencyRepairReport {
	cfg = cfg.withDefaults()
	requested := normalizeHarnessDependencyRepairTools(names)
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, harnessDependencyRepairTotalWait)
		defer cancel()
	}
	report := HarnessDependencyRepairReport{
		Results: make([]HarnessDependencyRepairResult, 0, len(requested)),
	}
	states := make(map[string]HarnessDependencyView, 4)
	for _, name := range harnessDependencyNames() {
		states[name] = probeHarnessDependency(cfg, baseEnv, name)
	}
	initialNode := states["node"]
	for _, name := range requested {
		current := states[name]
		result := HarnessDependencyRepairResult{Name: name}
		if current.Available {
			result.OK = true
			result.Strategy = "existing"
			result.Detail = name + " 已可用，无需修复"
			dep := current
			dep.RepairHint = ""
			result.Dependency = &dep
			report.Results = append(report.Results, result)
			continue
		}
		if !initialNode.Available {
			result.OK = false
			result.Detail = fmt.Sprintf("缺少可用的 Node（%s），无法自动修复 %s；请安装 Node 24+ 或配置 PATH 后重试。", initialNode.StateLabel(), name)
			dep := current
			result.Dependency = &dep
			report.Results = append(report.Results, result)
			continue
		}
		dep, changed, strategy, detail, attempts := repairOneHarnessDependency(ctx, cfg, baseEnv, name, states)
		states[name] = dep
		if dep.Available {
			report.Changed = true
		}
		result.OK = dep.Available
		result.Changed = changed && dep.Available
		result.Strategy = strategy
		result.Detail = detail
		result.Attempts = attempts
		depCopy := dep
		result.Dependency = &depCopy
		report.Results = append(report.Results, result)
	}

	finalViews := harnessDependencyViews(cfg, baseEnv)
	report.Dependencies = finalViews
	finalByID := make(map[string]HarnessDependencyView, len(finalViews))
	for _, dep := range finalViews {
		finalByID[dep.Name] = dep
	}
	allOK := finalByID["node"].Available
	failed := make([]string, 0, len(report.Results))
	for i := range report.Results {
		if dep, ok := finalByID[report.Results[i].Name]; ok {
			depCopy := dep
			report.Results[i].Dependency = &depCopy
			report.Results[i].OK = dep.Available
			if !dep.Available {
				allOK = false
				failed = append(failed, report.Results[i].Name)
			}
		} else if !report.Results[i].OK {
			allOK = false
			failed = append(failed, report.Results[i].Name)
		}
	}
	if !finalByID["node"].Available {
		failed = append([]string{"node"}, failed...)
	}
	report.OK = allOK
	switch {
	case report.OK && report.Changed:
		report.Message = "已自动修复依赖，可继续安装或切换组件。"
	case report.OK:
		report.Message = "依赖均已可用，无需修复。"
	default:
		report.Message = sanitizeHarnessError(fmt.Sprintf("自动修复未完成：%s 仍不可用；可重试、手动将 bin 目录加入 ~/.config/multica-web/env 的 PATH，或配置 %s / %s 指向离线 tgz。",
			strings.Join(uniqueStrings(failed), "、"), harnessNpmBundleEnv, harnessPnpmBundleEnv))
	}
	return report
}

func uniqueStrings(values []string) []string {
	out := make([]string, 0, len(values))
	seen := map[string]bool{}
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return out
}

// ensureHarnessDependency confirms one dependency before a component operation
// and attempts the same automatic repair used by the Web button. It returns the
// resolved executable path on success and a concise actionable error otherwise.
func ensureHarnessDependency(ctx context.Context, cfg Config, baseEnv []string, name string) (string, error) {
	cfg = cfg.withDefaults()
	view := probeHarnessDependency(cfg, baseEnv, name)
	if view.Available {
		return view.Path, nil
	}
	if !harnessDependencyNameValid(name) {
		return "", fmt.Errorf("缺少可用的 %s，无法自动修复；请先安装并配置 PATH", name)
	}
	report := repairHarnessDependencies(ctx, cfg, baseEnv, []string{name})
	if dep, ok := dependencyByName(report.Dependencies, name); ok && dep.Available {
		return dep.Path, nil
	}
	detail := report.Message
	for _, result := range report.Results {
		if result.Name == name && strings.TrimSpace(result.Detail) != "" {
			detail = result.Detail
			break
		}
	}
	return "", fmt.Errorf("无法自动修复 %s 依赖：%s", name, sanitizeHarnessError(detail))
}

func dependencyByName(views []HarnessDependencyView, name string) (HarnessDependencyView, bool) {
	for _, view := range views {
		if view.Name == name {
			return view, true
		}
	}
	return HarnessDependencyView{}, false
}
