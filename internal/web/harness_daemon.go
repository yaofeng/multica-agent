package web

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HarnessDaemonRuntimeView summarizes what the running daemon actually sees
// for one Harness tool: whether it registered the provider, which executable
// path/version it resolves from its own environment, and whether that differs
// from the Web-managed CLI entry.
type HarnessDaemonRuntimeView struct {
	DaemonRunning       bool   `json:"daemon_running"`
	Checked             bool   `json:"checked"`
	Registered          bool   `json:"registered"`
	Pending             bool   `json:"pending,omitempty"`
	Path                string `json:"path,omitempty"`
	PathDisplay         string `json:"path_display,omitempty"`
	Version             string `json:"version,omitempty"`
	ExpectedPath        string `json:"expected_path,omitempty"`
	ExpectedDisplay     string `json:"expected_display,omitempty"`
	Mismatch            bool   `json:"mismatch"`
	NeedsRestart        bool   `json:"needs_restart"`
	NotInstalled        bool   `json:"not_installed,omitempty"`
	CompatIncompatible  bool   `json:"compat_incompatible,omitempty"`
	ProfileProbeChecked bool   `json:"profile_probe_checked,omitempty"`
	ProfileProbeOK      bool   `json:"profile_probe_ok,omitempty"`
	ProfileProbeDetail  string `json:"profile_probe_detail,omitempty"`
	Message             string `json:"message,omitempty"`
	Hint                string `json:"hint,omitempty"`
}

func pendingHarnessDaemonRuntimeView(view HarnessToolView) HarnessDaemonRuntimeView {
	return HarnessDaemonRuntimeView{
		Pending:         true,
		ExpectedPath:    view.CLIPath,
		ExpectedDisplay: view.CLIDisplay,
		Message:         "正在检测 daemon 任务发现状态…",
	}
}

func (v HarnessDaemonRuntimeView) StatusLabel() string {
	if v.Pending {
		return "加载中…"
	}
	if !v.DaemonRunning {
		return "daemon 未运行"
	}
	if v.NotInstalled {
		return "未安装"
	}
	if v.CompatIncompatible {
		return "插件不兼容"
	}
	if v.ProfileProbeChecked && !v.ProfileProbeOK {
		return "profile 探测失败"
	}
	if v.Mismatch {
		if v.Path == "" {
			return "未发现任务入口"
		}
		return "发现路径不一致"
	}
	if v.Checked && !v.Registered {
		return "未注册为运行时"
	}
	if !v.Checked {
		return "未确认"
	}
	return "已发现"
}

func (v HarnessDaemonRuntimeView) StatusTone() string {
	if v.Pending {
		return "muted"
	}
	if !v.DaemonRunning {
		return "muted"
	}
	if v.NotInstalled {
		return "muted"
	}
	if v.CompatIncompatible || (v.ProfileProbeChecked && !v.ProfileProbeOK) || v.Mismatch || (v.Checked && !v.Registered) || !v.Checked {
		return "warn"
	}
	return "ok"
}

func (v HarnessDaemonRuntimeView) ShowWarning() bool {
	if v.Pending {
		return false
	}
	if v.Message == "" && v.Hint == "" {
		return false
	}
	return v.NeedsRestart || v.CompatIncompatible || (v.ProfileProbeChecked && !v.ProfileProbeOK)
}

// sameExecutablePath compares paths after resolving symlinks so a managed bin
// link and the version binary it points at count as the same entry.
func sameExecutablePath(left, right string) bool {
	if strings.TrimSpace(left) == "" || strings.TrimSpace(right) == "" {
		return false
	}
	return filepath.Clean(resolveExecutable(left)) == filepath.Clean(resolveExecutable(right))
}

func harnessExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func harnessEnvToolPathVariable(toolID string) string {
	switch toolID {
	case "claude":
		return "MULTICA_CLAUDE_PATH"
	case "codex":
		return "MULTICA_CODEX_PATH"
	case "dsh":
		return "MULTICA_DSH_PATH"
	default:
		return ""
	}
}

// daemonDiscoveredHarnessPath resolves the executable the daemon would probe
// for tool under the supplied daemon-perspective environment. For codex/dsh,
// MULTICA_*_PATH points at the Web wrapper, so the wrapper's own resolution
// rules are applied to discover the real tool binary.
func daemonDiscoveredHarnessPath(tool HarnessTool, env []string) string {
	configured := ""
	if name := harnessEnvToolPathVariable(tool.ID); name != "" {
		configured = strings.TrimSpace(environmentValue(env, name))
	}
	if configured != "" {
		if !harnessExecutableFile(configured) {
			return ""
		}
		if tool.Direct {
			return configured
		}
		wrapperEnv := normalizeWrapperEnvironment(env)
		if resolved, err := findRealTool(tool.ID, wrapperEnv, nil, configured); err == nil {
			return resolved
		}
		return ""
	}
	if resolved, err := findRealTool(tool.ID, env, nil, ""); err == nil {
		return resolved
	}
	// The daemon falls back to a login shell for bare command names. Mirror
	// the common host install prefixes login shells expose (for example the
	// old ~/.npm-global/bin/claude), without ever prepending the managed
	// Harness bin here: this probe must reflect the daemon's current view.
	home := strings.TrimSpace(environmentValue(env, "HOME"))
	candidates := []string{"/usr/local/bin", "/opt/homebrew/bin"}
	if home != "" {
		candidates = append([]string{
			filepath.Join(home, ".local", "bin"),
			filepath.Join(home, ".npm-global", "bin"),
		}, candidates...)
	}
	for _, dir := range candidates {
		candidate := filepath.Join(dir, tool.ID)
		if harnessExecutableFile(candidate) {
			return candidate
		}
	}
	return ""
}

func harnessLinkVersion(cfg Config, toolID string) string {
	link := harnessLinkPath(cfg, toolID)
	target, err := os.Readlink(link)
	if err != nil {
		return ""
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(link), target)
	}
	target = filepath.Clean(target)
	rel, err := filepath.Rel(harnessRoot(cfg), target)
	if err == nil {
		parts := strings.Split(filepath.ToSlash(rel), "/")
		if len(parts) >= 4 && parts[0] == "versions" && parts[1] == toolID {
			return normalizeHarnessVersion(parts[2])
		}
	}
	return readHarnessVersionFile(harnessVersionMarker(filepath.Dir(filepath.Dir(target))))
}

func probeDaemonDiscoveredVersion(cfg Config, toolID, path string) string {
	if path == "" || !harnessExecutableFile(path) {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), cfg.CLIProbeTimeout)
	defer cancel()
	output, err := cfg.RunCommand(ctx, path, "--version")
	if err != nil {
		return ""
	}
	return extractHarnessVersion(string(output))
}

// buildHarnessDaemonRuntime computes one tool's discovery summary. status is
// the sanitized daemon status result and checked reports whether that command
// succeeded; daemonEnv is the running daemon's environment view (or the
// environment a restart would use when the process environment is unreadable).
func buildHarnessDaemonRuntime(cfg Config, tool HarnessTool, view HarnessToolView, selection harnessSelection, status sanitizedDaemonStatus, checked, running bool, daemonEnv []string) HarnessDaemonRuntimeView {
	cfg = cfg.withDefaults()
	out := HarnessDaemonRuntimeView{
		DaemonRunning:   running,
		Checked:         checked,
		ExpectedPath:    view.CLIPath,
		ExpectedDisplay: view.CLIDisplay,
	}
	if !running {
		return out
	}
	out.Registered = checked && daemonStatusHasAgent(status, tool.ID)
	actual := daemonDiscoveredHarnessPath(tool, daemonEnv)
	out.Path = actual
	out.PathDisplay = harnessDisplayPath(actual, cfg.Home)
	if actual != "" {
		if sameExecutablePath(actual, view.CLIPath) {
			out.Version = harnessLinkVersion(cfg, tool.ID)
			if out.Version == "" {
				out.Version = strings.TrimSpace(selection.Current[tool.ID])
			}
		} else {
			out.Version = probeDaemonDiscoveredVersion(cfg, tool.ID, actual)
		}
	}
	expectedExists := view.Executable || harnessExecutableFile(view.CLIPath)
	out.Mismatch = expectedExists && !sameExecutablePath(actual, view.CLIPath)
	out.NotInstalled = !expectedExists && actual == ""

	compat := view.Compatibility
	versionForCompat := out.Version
	if versionForCompat == "" {
		versionForCompat = view.CurrentVersion
	}
	compatIncompatible := false
	probeFailed := false
	probeDetail := ""
	if tool.ID == "dsh" {
		if compat == nil && versionForCompat != "" {
			compat = dshCompatibilityFor(cfg, versionForCompat)
		}
		if !out.NotInstalled && compat != nil && strings.TrimSpace(compat.Requirement) != "" && versionForCompat != "" &&
			!satisfiesHarnessSemverRange(versionForCompat, compat.Requirement) {
			compatIncompatible = true
			probeFailed = true
		}
		if !compatIncompatible && out.Registered && actual != "" && !out.NotInstalled {
			profileStatus := inspectDSHProfile(cfg, daemonEnv)
			if !profileStatus.OK() {
				out.ProfileProbeChecked = true
				out.ProfileProbeOK = false
				probeFailed = true
				probeDetail = dshProfileGuidance(cfg, profileStatus)
				out.ProfileProbeDetail = probeDetail
			} else {
				ctx, cancel := context.WithTimeout(context.Background(), harnessDSHProbeTimeout)
				result := runHarnessProfileProbe(ctx, cfg, actual, daemonEnv)
				cancel()
				out.ProfileProbeChecked = true
				out.ProfileProbeOK = result.OK
				if !result.OK {
					probeFailed = true
					probeDetail = strings.TrimSpace(result.Detail)
					if probeDetail == "" {
						probeDetail = "未返回 probe 结果"
					}
					out.ProfileProbeDetail = probeDetail
				}
			}
		}
		if compatIncompatible {
			out.ProfileProbeChecked = true
			out.ProfileProbeOK = false
			out.CompatIncompatible = true
		}
		if probeFailed {
			out.Registered = false
		}
	}

	if checked && !out.Registered && expectedExists && !out.NotInstalled {
		out.NeedsRestart = true
	}
	if out.Mismatch {
		out.NeedsRestart = true
	}
	if compatIncompatible {
		out.NeedsRestart = false
	}
	if probeFailed && !compatIncompatible && !out.NeedsRestart {
		out.NeedsRestart = true
	}
	switch {
	case compatIncompatible:
		plugin := "Multica DSH 插件"
		if compat != nil && compat.PluginLabel() != "" {
			plugin = "Multica DSH 插件 " + compat.PluginLabel()
		}
		versionText := versionForCompat
		if versionText == "" {
			versionText = "当前版本"
		}
		requirement := ""
		if compat != nil {
			requirement = compat.Requirement
		}
		out.Message = "当前 DSH " + versionText + " 与 " + plugin + " 不兼容（插件要求 DSH 版本 " + requirement + "），daemon 不会注册 DSH 运行时。"
		out.Hint = "请先切换到兼容版本（" + requirement + "）；切换后重启 daemon 生效。"
		out.ProfileProbeDetail = out.Message
	case probeFailed:
		if probeDetail == "" {
			probeDetail = "未返回 probe 结果"
		}
		if strings.Contains(probeDetail, "缺少 DSH profile") || strings.Contains(probeDetail, "DSH profile 不合法") || strings.Contains(probeDetail, "DSH profile 需要手动迁移") || strings.Contains(probeDetail, "DSH profile 缺少运行时") {
			out.Message = probeDetail + "；daemon 未注册 DSH 运行时。"
			out.Hint = "修复 DSH profile 后重启 daemon。"
		} else {
			out.Message = "DSH profile 探测失败：" + probeDetail + "；daemon 未注册 DSH 运行时。"
			out.Hint = "请检查 DSH profile 与 Multica 插件安装，修复后重启 daemon。"
		}
	case out.Mismatch && actual == "":
		out.Message = "daemon 尚未发现该工具的可执行文件，受管任务入口为 " + out.ExpectedDisplay + "。"
	case out.Mismatch:
		detail := out.PathDisplay
		if out.Version != "" {
			detail += "（" + out.Version + "）"
		}
		out.Message = "daemon 实际发现 " + detail + "，与卡片受管入口 " + out.ExpectedDisplay + " 不一致。"
	case checked && !out.Registered && expectedExists:
		out.Message = "daemon 尚未将该工具注册为运行时，受管入口已指向 " + out.ExpectedDisplay + "。"
	case actual != "" && !sameExecutablePath(actual, view.CLIPath):
		out.Message = "当前由 daemon 使用宿主路径 " + out.PathDisplay + "。"
	}
	if out.NeedsRestart && out.Hint == "" {
		out.Hint = "重启 daemon 后重新探测任务入口；正在运行的任务可能中断。"
	}
	if !checked && actual == "" && out.Message == "" {
		out.Message = "无法读取 daemon 任务发现状态；可刷新或重启 daemon 后重试。"
	}
	return out
}

func daemonStatusHasAgent(status sanitizedDaemonStatus, toolID string) bool {
	if len(status.Agents) == 0 {
		return false
	}
	for _, agent := range status.Agents {
		normalized := strings.ToLower(strings.TrimSpace(agent))
		switch normalized {
		case "claude-code":
			normalized = "claude"
		}
		if normalized == toolID {
			return true
		}
	}
	return false
}

// readDaemonProcessDiscoveryEnv reads only the whitelisted environment fields
// that influence tool discovery from a running daemon process on Linux. Full
// daemon environment contents are never retained or displayed.
func readDaemonProcessDiscoveryEnv(pid int) ([]string, bool) {
	if pid <= 0 {
		return nil, false
	}
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, false
	}
	allowed := map[string]bool{
		"PATH":                true,
		"HOME":                true,
		"MULTICA_CLAUDE_PATH": true,
		"MULTICA_CODEX_PATH":  true,
		"MULTICA_DSH_PATH":    true,
		"MULTICA_HARNESS_DIR": true,
	}
	seen := make(map[string]bool)
	out := make([]string, 0, len(allowed))
	for _, entry := range strings.Split(string(raw), "\x00") {
		name := entry
		if idx := strings.IndexByte(entry, '='); idx >= 0 {
			name = entry[:idx]
		}
		if allowed[name] && !seen[name] && strings.Contains(entry, "=") {
			seen[name] = true
			out = append(out, entry)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

// harnessDaemonDiscoveryContext returns the connection mode and target used for
// daemon status queries and environment reconstruction.
func (c *RuntimeController) harnessDaemonDiscoveryContext() (string, CredentialTarget) {
	mode := ConnectionModeInherited
	var target CredentialTarget
	if c == nil || c.store == nil {
		return mode, target
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return mode, target
	}
	if snapshot.Connections.Multica.Mode != "" {
		mode = snapshot.Connections.Multica.Mode
	}
	if mode == ConnectionModeTakeover {
		profileCfg, _ := readProfileConfig(c.cfg.Home, NormalizeRuntimeProfile(c.cfg.Profile))
		if effective := c.effectiveRecord(snapshot, profileCfg); effective != nil {
			target = effective.Target
		}
	}
	return mode, target
}

func (c *RuntimeController) harnessPageReadOnly() bool {
	if c == nil || c.store == nil {
		return true
	}
	if c.writeBlockedError() != nil {
		return true
	}
	if _, err := c.store.Snapshot(); err != nil {
		return true
	}
	return false
}
