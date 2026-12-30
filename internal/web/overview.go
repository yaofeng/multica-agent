package web

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

type MountStatus struct {
	Path     string `json:"path"`
	Display  string `json:"display"`
	Exists   bool   `json:"exists"`
	Writable bool   `json:"writable"`
	Status   string `json:"status"`
}

type CLIInfo struct {
	Name      string `json:"name"`
	Version   string `json:"version"`
	Path      string `json:"path"`
	Available bool   `json:"available"`
	Status    string `json:"status"`
}

type StateOverview struct {
	Status        string `json:"status"`
	Label         string `json:"label"`
	Priority      string `json:"priority,omitempty"`
	Reason        string `json:"reason,omitempty"`
	Message       string `json:"message,omitempty"`
	Recovery      string `json:"recovery,omitempty"`
	PrimaryAction string `json:"primary_action,omitempty"`
}

type Overview struct {
	NativeMode       bool             `json:"-"`
	State            StateOverview    `json:"state"`
	GeneratedAt      string           `json:"generated_at"`
	UpdatedLabel     string           `json:"updated_label"`
	Hostname         string           `json:"hostname"`
	OS               string           `json:"os"`
	Arch             string           `json:"arch"`
	User             string           `json:"user"`
	Uptime           string           `json:"uptime"`
	Workdir          string           `json:"workdir"`
	Device           string           `json:"device"`
	Profile          string           `json:"profile"`
	DefaultWorkspace string           `json:"default_workspace"`
	Mounts           []MountStatus    `json:"mounts"`
	WritableMounts   int              `json:"writable_mounts"`
	TotalMounts      int              `json:"total_mounts"`
	CLIs             []CLIInfo        `json:"clis"`
	Multica          *OverviewMultica `json:"multica,omitempty"`
	Magpie           *OverviewMagpie  `json:"magpie,omitempty"`
	Sync             *OverviewSync    `json:"sync,omitempty"`
}

type OverviewSync struct {
	Label          string   `json:"label"`
	Tone           string   `json:"tone,omitempty"`
	Detail         string   `json:"detail,omitempty"`
	LastAt         string   `json:"last_at,omitempty"`
	LastStatus     string   `json:"last_status,omitempty"`
	WrittenCount   int      `json:"written_count,omitempty"`
	Targets        []string `json:"targets,omitempty"`
	PendingSync    bool     `json:"pending_sync,omitempty"`
	ShowResultLink bool     `json:"show_result_link,omitempty"`
}

type OverviewNotice struct {
	Priority string `json:"priority"`
	Message  string `json:"message,omitempty"`
	Action   string `json:"action,omitempty"`
	Href     string `json:"href,omitempty"`
}

type OverviewMultica struct {
	State            string          `json:"state"`
	Label            string          `json:"label"`
	Mode             string          `json:"mode,omitempty"`
	DaemonState      string          `json:"daemon_state"`
	DaemonLabel      string          `json:"daemon_label"`
	DaemonRunning    bool            `json:"daemon_running"`
	DaemonDetail     string          `json:"daemon_detail,omitempty"`
	DaemonFailure    *FailureInfo    `json:"daemon_failure,omitempty"`
	LastLogin        *ResultSummary  `json:"last_login,omitempty"`
	DefaultWorkspace string          `json:"default_workspace,omitempty"`
	EffectiveTarget  string          `json:"effective_target,omitempty"`
	EffectiveSource  string          `json:"effective_source,omitempty"`
	Notice           *OverviewNotice `json:"notice,omitempty"`
	ServiceURL       string          `json:"-"`
}

// DaemonDotClass returns the summary-tile status dot for the daemon tile.
// Green when the daemon is running, yellow for a daemon error, and gray when
// stopped, unstarted, or unavailable.
func (o Overview) DaemonDotClass() string {
	if o.Multica == nil {
		return ""
	}
	if o.Multica.DaemonRunning {
		return "ok"
	}
	if o.Multica.State == MulticaStateDaemonError || o.Multica.DaemonFailure != nil {
		return "warn"
	}
	return ""
}

// LoginDotClass returns the summary-tile status dot for the last-login tile.
// Green for a successful login, yellow for a failure, and gray for no record.
func (o Overview) LoginDotClass() string {
	if o.Multica == nil || o.Multica.LastLogin == nil {
		return ""
	}
	switch o.Multica.LastLogin.Status {
	case "成功":
		return "ok"
	case "失败":
		return "warn"
	default:
		return ""
	}
}

// OverviewMagpie is the read-only summary card for Magpie. It is rendered in
// the card grid only; Magpie never contributes to the top overview notice
// banner, which stays reserved for state-store and Multica login/daemon issues.
type OverviewMagpie struct {
	State           string                   `json:"state"`
	Label           string                   `json:"label"`
	Source          string                   `json:"source"`
	Mode            string                   `json:"mode,omitempty"`
	Target          string                   `json:"target,omitempty"`
	KeyConfigured   bool                     `json:"key_configured"`
	KeyLabel        string                   `json:"key_label,omitempty"`
	Action          string                   `json:"action"`
	Href            string                   `json:"href"`
	GoSync          bool                     `json:"go_sync,omitempty"`
	RecoveryAction  string                   `json:"recovery_action,omitempty"`
	NoSyncScopeText string                   `json:"no_sync_scope_text,omitempty"`
	LockHeld        bool                     `json:"lock_held,omitempty"`
	StartupRender   *MagpieStartupRenderView `json:"startup_render,omitempty"`
}

// ShowStartupRender mirrors MagpiePageView.ShowStartupRender for the overview
// card: manual recovery already explains the condition in its recovery line,
// so failed, partial and pending startup panels are not repeated there. Under
// the runtime lock the panel stays (it is the card's only explanation of the
// lock), but the template suppresses its retry button.
func (o OverviewMagpie) ShowStartupRender() bool {
	if o.StartupRender == nil {
		return false
	}
	if o.State == MagpieStateRecovery {
		switch o.StartupRender.Status {
		case magpieStartupStatusFailed, magpieStartupStatusPartial, magpieStartupStatusPending:
			return false
		}
	}
	return true
}

func overviewMagpieFor(view MagpiePageView) *OverviewMagpie {
	card := &OverviewMagpie{
		State:         view.Status.State,
		Label:         view.Status.Label,
		Mode:          view.Status.Mode,
		Target:        view.Target,
		KeyConfigured: view.KeyConfigured,
		Href:          "/magpie",
		GoSync:        view.GoSync,
		LockHeld:      view.Status.LockHeld,
	}
	keyLabel := ""
	if view.KeyConfigured {
		keyLabel = "密钥已配置"
	} else {
		keyLabel = "密钥未配置"
	}
	switch view.Status.State {
	case MagpieStateUnconfigured:
		card.Source = "未配置"
		card.Action = "配置"
		card.KeyLabel = keyLabel
	case MagpieStateInherited:
		card.Source = "环境变量"
		card.Action = "查看 Magpie"
		card.KeyLabel = keyLabel
		card.StartupRender = copyMagpieStartupView(view.StartupRender)
	case MagpieStateTakeover:
		card.Source = "Web 管理 · 重建后保留"
		if view.NativeMode {
			card.Source = "Web 管理"
		}
		card.Action = "查看 Magpie"
		card.KeyLabel = keyLabel
		card.NoSyncScopeText = view.NoSyncScopeText
	case MagpieStateDisabled:
		card.Source = "Web 管理"
		card.Action = "恢复继承配置"
		card.KeyLabel = keyLabel
	case MagpieStateRecovery:
		card.Source = "运行标记或状态需人工核对"
		card.Action = "查看处理入口"
		card.RecoveryAction = view.Status.RecoveryAction
		card.StartupRender = copyMagpieStartupView(view.StartupRender)
	default:
		card.Source = "未知"
		card.Action = "查看 Magpie"
	}
	return card
}

func applyMagpieOverview(overview *Overview, view MagpiePageView) {
	overview.Magpie = overviewMagpieFor(view)
}

func applySyncOverview(overview *Overview, view SyncPageView, now time.Time) {
	card := &OverviewSync{
		Label:          view.HeaderLabel(),
		Tone:           view.HeaderTone(),
		PendingSync:    view.PendingSync,
		ShowResultLink: view.ShowResultLink(),
	}
	if view.LastSync != nil {
		card.LastAt = view.LastSync.At
		card.LastStatus = view.LastSync.Status
		if view.LastSync.Pending {
			card.LastStatus = SyncResultPending
		}
		card.WrittenCount = view.LastSync.WrittenCount
		card.Targets = append([]string(nil), view.LastSync.Targets...)
		if len(card.Targets) == 0 {
			for _, item := range view.LastSync.Items {
				card.Targets = append(card.Targets, item.Tool)
			}
		}
		timeText := view.LastSync.At
		if formatted := formatAdminTime(view.LastSync.At, now); formatted.Display != "" {
			timeText = formatted.Display
		}
		card.Detail = timeText + " · " + view.LastSyncToolList()
	} else {
		card.Detail = "暂无记录 · 未选择工具"
	}
	overview.Sync = card
}

// currentLastLoginFailure only surfaces a login failure recorded for the
// credential version currently saved in Web. Historical failures from an older
// version must not mask the new connection's 待登录 state.
func currentLastLoginFailure(view MulticaPageView) *ResultSummary {
	if view.LastLogin == nil || view.LastLogin.Status != "失败" {
		return nil
	}
	if view.Saved.Configured {
		if view.LastLogin.CredentialVersion <= 0 || view.LastLogin.CredentialVersion != view.Saved.CredentialVersion {
			return nil
		}
		return view.LastLogin
	}
	if view.LastLogin.CredentialVersion != 0 {
		return nil
	}
	return view.LastLogin
}

func overviewNoticeFor(view MulticaPageView) *OverviewNotice {
	failure := currentLastLoginFailure(view)
	switch {
	case view.Status.State == MulticaStateRecovery:
		return &OverviewNotice{Priority: "需人工恢复", Message: view.Status.Reason, Action: "查看恢复步骤", Href: "/multica"}
	case view.Status.State == MulticaStateDisabled:
		return &OverviewNotice{Priority: "已停用", Message: "Multica 已在 Web 管理台停用。", Action: "查看 Multica", Href: "/multica"}
	case view.Status.State == MulticaStateDaemonError || failure != nil:
		message := "daemon 未在运行。"
		if view.Status.Failure != nil {
			message = view.Status.Failure.Class + " · " + view.Status.Failure.Reason
		} else if failure != nil {
			message = "最近一次登录失败（" + failure.Detail + "）。"
		}
		return &OverviewNotice{Priority: "登录或 daemon 异常", Message: message, Action: "查看并重试", Href: "/multica"}
	case view.Status.State == MulticaStateNeedLogin:
		return &OverviewNotice{Priority: "待登录", Message: "Multica 尚未登录。", Action: "前往登录", Href: "/multica"}
	case view.Status.State == MulticaStateRestart:
		return &OverviewNotice{Priority: "待重启", Message: "登录已更新，daemon 仍在使用旧登录运行。", Action: "查看待重启", Href: "/multica"}
	case view.Status.State == MulticaStateStopped:
		return nil
	default:
		return &OverviewNotice{Priority: "运行正常", Message: "Multica daemon 正在运行。", Action: "查看详情", Href: "/multica"}
	}
}

func applyRuntimeOverview(overview *Overview, view MulticaPageView) {
	serviceURL := view.Effective.Target
	if serviceURL == "" {
		serviceURL = view.Saved.Target
	}
	summary := &OverviewMultica{
		State: view.Status.State, Label: view.Status.Label, Mode: view.Status.Mode,
		DaemonState: view.Daemon.State, DaemonLabel: view.Daemon.Label,
		DaemonRunning: view.Daemon.Running, DaemonDetail: view.Daemon.Detail,
		DaemonFailure: view.Daemon.Failure, LastLogin: view.LastLogin,
		DefaultWorkspace: view.DefaultWorkspace,
		EffectiveTarget:  view.Effective.Target, EffectiveSource: view.Effective.Source,
		Notice: overviewNoticeFor(view), ServiceURL: serviceURL,
	}
	overview.Multica = summary
	if view.DefaultWorkspace != "" {
		overview.DefaultWorkspace = view.DefaultWorkspace
	}
}

func (s *Server) collectOverview(full bool) Overview {
	var overview Overview
	if full {
		overview = CollectOverviewWithState(s.cfg, s.stateErr)
	} else {
		overview = CollectOverviewShellWithState(s.cfg, s.stateErr)
	}
	if s.runtime != nil {
		view := s.runtime.buildPageViewWithOptions(false, false)
		if view.DeviceName != "" {
			overview.Device = view.DeviceName
		}
		applyRuntimeOverview(&overview, view)
		applyMagpieOverview(&overview, s.runtime.magpiePageView())
		applySyncOverview(&overview, s.runtime.syncPageView(""), s.cfg.Now())
	}
	if overview.Multica != nil && overview.Multica.ServiceURL == "" {
		if target, err := ValidateInheritedServerURL(s.cfg.withDefaults().ServerURL); err == nil {
			overview.Multica.ServiceURL = target.String()
		}
	}
	return overview
}

// ShellView holds the cheap, already-rendered runtime summary used by the
// left sidebar and bottom runtime status on every authenticated page.
type ShellView struct {
	Active          string
	Hostname        string
	StatusLabel     string
	StatusTone      string
	Uptime          string
	MagpieDot       string
	WebVersion      string
	LatestVersion   string
	UpdateAvailable bool
	UpgradeRunning  bool
	NativeMode      bool
}

func shellStateTone(state string) string {
	if state == "ready" {
		return "ok"
	}
	return "warn"
}

func shellMagpieDotFromView(view *MagpiePageView) string {
	if view == nil {
		return ""
	}
	switch view.Status.State {
	case MagpieStateRecovery, MagpieStateDisabled:
		return "warn"
	}
	if view.StartupRender != nil && (view.StartupRender.Status == magpieStartupStatusPartial || view.StartupRender.Status == magpieStartupStatusFailed) {
		return "warn"
	}
	return ""
}

func shellMagpieDotFromOverview(card *OverviewMagpie) string {
	if card == nil {
		return ""
	}
	switch card.State {
	case MagpieStateRecovery, MagpieStateDisabled:
		return "warn"
	}
	if card.StartupRender != nil && (card.StartupRender.Status == magpieStartupStatusPartial || card.StartupRender.Status == magpieStartupStatusFailed) {
		return "warn"
	}
	return ""
}

func shellViewFromOverview(overview Overview) ShellView {
	return ShellView{
		Active:      "overview",
		Hostname:    overview.Hostname,
		StatusLabel: overview.State.Label,
		StatusTone:  shellStateTone(overview.State.Status),
		Uptime:      overview.Uptime,
		MagpieDot:   shellMagpieDotFromOverview(overview.Magpie),
	}
}

func (s *Server) shellBase(active string) ShellView {
	cfg := s.cfg.withDefaults()
	hostname := "未知"
	if value, err := cfg.Hostname(); err == nil && value != "" {
		hostname = value
	}
	state := classifyStateOverview(s.stateErr)
	shell := ShellView{
		Active:      active,
		Hostname:    hostname,
		StatusLabel: state.Label,
		StatusTone:  shellStateTone(state.Status),
		Uptime:      formatUptime(cfg.Now().Sub(cfg.StartedAt)),
	}
	if s.updates != nil {
		s.updates.applyShell(&shell)
	}
	return shell
}

func (s *Server) shellForMultica(view MulticaPageView) ShellView {
	shell := s.shellBase("multica")
	if s.runtime != nil {
		magpie := s.runtime.magpiePageView()
		shell.MagpieDot = shellMagpieDotFromView(&magpie)
	}
	return shell
}

func (s *Server) shellForMagpie(view MagpiePageView) ShellView {
	shell := s.shellBase("magpie")
	shell.MagpieDot = shellMagpieDotFromView(&view)
	return shell
}

func (s *Server) shellForHarness() ShellView {
	shell := s.shellBase("harness")
	if s.runtime != nil {
		magpie := s.runtime.magpiePageView()
		shell.MagpieDot = shellMagpieDotFromView(&magpie)
	}
	return shell
}

func (s *Server) shellForSync() ShellView {
	shell := s.shellBase("sync")
	if s.runtime != nil {
		magpie := s.runtime.magpiePageView()
		shell.MagpieDot = shellMagpieDotFromView(&magpie)
	}
	return shell
}

var cliNames = []string{"multica", "claude", "codex", "dsh"}

func defaultAccessCheck(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("not a directory")
	}
	return syscall.Access(path, 2)
}

func shortHomePath(path, home string) string {
	if home == "" {
		return path
	}
	cleanPath := filepath.Clean(path)
	cleanHome := filepath.Clean(home)
	if cleanPath == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanPath, prefix) {
		return "~/" + strings.TrimPrefix(cleanPath, prefix)
	}
	return cleanPath
}

func formatUptime(duration time.Duration) string {
	if duration < 0 {
		duration = 0
	}
	totalSeconds := int64(duration / time.Second)
	days := totalSeconds / 86400
	hours := (totalSeconds % 86400) / 3600
	minutes := (totalSeconds % 3600) / 60
	seconds := totalSeconds % 60
	switch {
	case days > 0:
		return fmt.Sprintf("%d 天 %d 小时", days, hours)
	case hours > 0:
		return fmt.Sprintf("%d 小时 %d 分", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%d 分 %d 秒", minutes, seconds)
	default:
		return fmt.Sprintf("%d 秒", seconds)
	}
}

func parseOSRelease(raw []byte) string {
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "PRETTY_NAME=") {
			continue
		}
		value := strings.TrimPrefix(line, "PRETTY_NAME=")
		value = strings.Trim(value, `"'`)
		if value != "" {
			return value
		}
	}
	return ""
}

func sanitizeVersion(raw []byte) string {
	line := strings.TrimSpace(string(raw))
	if index := strings.IndexAny(line, "\r\n"); index >= 0 {
		line = line[:index]
	}
	var builder strings.Builder
	for _, r := range line {
		if r == '\t' {
			r = ' '
		}
		if unicode.IsControl(r) {
			continue
		}
		builder.WriteRune(r)
	}
	cleaned := strings.TrimSpace(builder.String())
	runes := []rune(cleaned)
	if len(runes) > 160 {
		cleaned = string(runes[:160])
	}
	return cleaned
}

const versionTokenPattern = `\d+\.\d+\.\d+(?:[-+][0-9A-Za-z][0-9A-Za-z.]*)?`

var (
	ansiEscapePattern        = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)
	bareVersionLinePattern   = regexp.MustCompile(`^v?(` + versionTokenPattern + `)(?:\s+\(.*\))?$`)
	versionDiagnosticPattern = regexp.MustCompile(`(?i)\b(?:warnings?|warn|errors?|err|notice|info|debug|trace|fatal|critical|deprecated|deprecation)\b`)
	cliVersionAliases        = map[string][]string{
		"multica": {"multica"},
		"claude":  {"claude"},
		"codex":   {"codex", "codex-cli"},
		"dsh":     {"dsh"},
	}
)

func versionPrefixLinePattern(aliases []string) *regexp.Regexp {
	var quoted []string
	for _, alias := range aliases {
		alias = strings.TrimSpace(alias)
		if alias != "" {
			quoted = append(quoted, regexp.QuoteMeta(alias))
		}
	}
	if len(quoted) == 0 {
		return nil
	}
	return regexp.MustCompile(`(?i)^(?:` + strings.Join(quoted, "|") + `)\s+(?:version\s+)?v?(` + versionTokenPattern + `)(?:\s.*)?$`)
}

// parseVersion extracts only a semantic version token from probe output. Lines
// carrying diagnostic words are skipped and a line beginning with the canonical
// tool name wins. The fallback accepts only a bare version line (optionally
// followed by a parenthetical note) or a line beginning with one of the tool's
// hardcoded aliases; other "name + version" lines are ignored. Unrecognized
// output yields an empty string so callers show 未知.
func parseVersion(name string, raw string) string {
	cleaned := ansiEscapePattern.ReplaceAllString(raw, "")
	var toolLinePattern *regexp.Regexp
	var aliasLinePattern *regexp.Regexp
	if name = strings.TrimSpace(name); name != "" {
		toolLinePattern = versionPrefixLinePattern([]string{name})
		aliasLinePattern = versionPrefixLinePattern(cliVersionAliases[strings.ToLower(name)])
	}
	fallbackVersion := ""
	for _, line := range strings.Split(cleaned, "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(line, "\r"))
		if line == "" {
			continue
		}
		// Strip remaining control characters before matching, but never return
		// any part of the line other than the captured version token.
		var builder strings.Builder
		for _, r := range line {
			if unicode.IsControl(r) {
				continue
			}
			builder.WriteRune(r)
		}
		line = strings.TrimSpace(builder.String())
		if line == "" || versionDiagnosticPattern.MatchString(line) {
			continue
		}
		if toolLinePattern != nil {
			if match := toolLinePattern.FindStringSubmatch(line); match != nil {
				return match[1]
			}
		}
		if fallbackVersion == "" {
			if match := bareVersionLinePattern.FindStringSubmatch(line); match != nil {
				fallbackVersion = match[1]
			} else if aliasLinePattern != nil {
				if match := aliasLinePattern.FindStringSubmatch(line); match != nil {
					fallbackVersion = match[1]
				}
			}
		}
	}
	return fallbackVersion
}

func probeCLI(cfg Config, name string) CLIInfo {
	cfg = cfg.withDefaults()
	info := CLIInfo{Name: name, Version: "未安装", Status: "未安装"}
	path, err := cfg.LookPath(name)
	if err != nil || strings.TrimSpace(path) == "" {
		return info
	}
	info.Path = path
	info.Version = "未知"
	info.Status = "未找到"
	ctx, cancel := context.WithTimeout(context.Background(), cfg.CLIProbeTimeout)
	defer cancel()
	var output []byte
	var runErr error
	func() {
		defer func() {
			if recover() != nil {
				runErr = errors.New("probe panicked")
			}
		}()
		output, runErr = cfg.RunCommand(ctx, path, "--version")
	}()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		info.Status = "检测超时"
		return info
	}
	if runErr != nil {
		info.Status = "检测失败"
		return info
	}
	info.Available = true
	info.Status = "可用"
	if version := parseVersion(name, string(output)); version != "" {
		info.Version = version
	}
	return info
}

func classifyStateOverview(err error) StateOverview {
	if err == nil {
		return StateOverview{Status: "ready", Label: "状态正常"}
	}
	result := StateOverview{
		Status:        "read_only",
		Label:         "状态只读待恢复",
		Priority:      "需人工恢复",
		PrimaryAction: "查看恢复步骤",
	}
	switch {
	case errors.Is(err, ErrStateKey):
		result.Reason = "master_key_missing"
		result.Message = "状态主密钥缺失，状态处于只读。"
		result.Recovery = "请从备份恢复状态主密钥后重启服务。"
	case errors.Is(err, ErrStateVersion):
		result.Reason = "unsupported_version"
		result.Message = "状态快照版本高于当前程序支持的版本，状态处于只读。"
		result.Recovery = "请使用支持该版本的程序，或恢复备份的状态快照后重启服务。"
	case errors.Is(err, ErrStateDecrypt):
		result.Reason = "master_key_mismatch"
		result.Message = "状态主密钥与快照不匹配，无法解密，状态处于只读。"
		result.Recovery = "请恢复与快照匹配的主密钥后重启服务。"
	case errors.Is(err, ErrStateCorrupt):
		result.Reason = "snapshot_corrupt"
		result.Message = "状态快照损坏或格式无效，状态处于只读。"
		result.Recovery = "请恢复备份的状态快照后重启服务。"
	default:
		result.Reason = "unavailable"
		result.Message = "状态存储当前不可用，状态处于只读。"
		result.Recovery = "请检查状态目录挂载与权限后重启服务。"
	}
	return result
}

// CollectOverview gathers read-only runtime information. A failing CLI,
// unreadable host detail or non-writable mount never prevents the other
// fields from being returned.
func CollectOverview(cfg Config) Overview {
	return CollectOverviewWithState(cfg, nil)
}

// CollectOverviewShellWithState returns the fast page shell (state, host,
// uptime and mount checks) without invoking any CLI probes. The overview page
// renders this immediately and loads each CLI independently.
func CollectOverviewShellWithState(cfg Config, stateErr error) Overview {
	overview := collectOverviewBase(cfg, stateErr)
	cfg = cfg.withDefaults()
	overview.CLIs = make([]CLIInfo, len(cliNames))
	for index, name := range cliNames {
		overview.CLIs[index] = CLIInfo{Name: name, Version: "检测中…", Status: "检测中"}
		// LookPath is a cheap local existence check (no subprocess): tools that
		// are not installed are shown as 未安装 immediately instead of a
		// permanent 检测中… placeholder while the browser probes the rest.
		if path, err := cfg.LookPath(name); err != nil || strings.TrimSpace(path) == "" {
			overview.CLIs[index] = CLIInfo{Name: name, Version: "未安装", Status: "未安装"}
		}
	}
	return overview
}

// CollectOverviewWithState also reports the sanitized state-store status. A
// read-only store is classified as requiring manual recovery while uptime and
// all other runtime details remain available from the current process.
func CollectOverviewWithState(cfg Config, stateErr error) Overview {
	overview := collectOverviewBase(cfg, stateErr)
	cfg = cfg.withDefaults()

	overview.CLIs = make([]CLIInfo, len(cliNames))
	var wait sync.WaitGroup
	for index, name := range cliNames {
		wait.Add(1)
		go func(index int, name string) {
			defer wait.Done()
			overview.CLIs[index] = probeCLI(cfg, name)
		}(index, name)
	}
	wait.Wait()
	return overview
}

// collectOverviewBase gathers only local, fast read-only runtime details.
func collectOverviewBase(cfg Config, stateErr error) Overview {
	cfg = cfg.withDefaults()
	now := cfg.Now()
	generatedAt := now.UTC().Format(time.RFC3339Nano)
	overview := Overview{
		NativeMode:       cfg.NativeMode,
		State:            classifyStateOverview(stateErr),
		GeneratedAt:      generatedAt,
		UpdatedLabel:     now.Format("15:04 MST"),
		Arch:             runtime.GOARCH,
		Uptime:           formatUptime(now.Sub(cfg.StartedAt)),
		Device:           cfg.DeviceName,
		Profile:          cfg.Profile,
		DefaultWorkspace: cfg.DefaultWorkspace,
	}
	if hostname, err := cfg.Hostname(); err == nil {
		overview.Hostname = hostname
	} else {
		overview.Hostname = "未知"
	}
	overview.OS = runtime.GOOS
	if raw, err := cfg.ReadFile("/etc/os-release"); err == nil {
		if pretty := parseOSRelease(raw); pretty != "" {
			overview.OS = pretty
		}
	}
	overview.User = cfg.Username()
	if workdir, err := cfg.Getwd(); err == nil {
		overview.Workdir = workdir
	} else {
		overview.Workdir = "未知"
	}

	access := cfg.AccessCheck
	if access == nil {
		access = defaultAccessCheck
	}
	workspacePath := "/workspace"
	if cfg.NativeMode {
		workspacePath = cfg.WorkspacesRoot
	}
	mountPaths := []string{
		workspacePath,
		filepath.Join(cfg.Home, ".multica"),
		cfg.HarnessDir,
		filepath.Join(cfg.Home, ".dsh"),
		filepath.Join(cfg.Home, ".codex"),
	}
	overview.Mounts = make([]MountStatus, 0, len(mountPaths))
	for _, path := range mountPaths {
		status := MountStatus{Path: path, Display: shortHomePath(path, cfg.Home)}
		err := access(path)
		switch {
		case err == nil:
			status.Exists, status.Writable, status.Status = true, true, "可写"
			overview.WritableMounts++
		case errors.Is(err, os.ErrNotExist):
			status.Status = "不存在"
		default:
			status.Exists, status.Writable, status.Status = true, false, "不可写"
		}
		overview.Mounts = append(overview.Mounts, status)
	}
	overview.TotalMounts = len(overview.Mounts)
	return overview
}
