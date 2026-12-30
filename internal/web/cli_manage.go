package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	CLIActionNone    = "none"
	CLIActionInstall = "install"
	CLIActionUpgrade = "upgrade"

	CLIConfirmAction = "cli_install"
)

// CLIInfoView describes the local Multica CLI state for the page and the
// version-management drawer. It contains no secrets and never accepts
// client-supplied paths or download URLs.
type CLIInfoView struct {
	NativeMode         bool     `json:"native_mode"`
	Container          bool     `json:"container"`
	CurrentState       string   `json:"current_state"`
	CurrentVersion     string   `json:"current_version,omitempty"`
	CurrentPath        string   `json:"current_path,omitempty"`
	CurrentReason      string   `json:"current_reason,omitempty"`
	CurrentUnverified  bool     `json:"current_unverified,omitempty"`
	Verified           bool     `json:"verified"`
	Recommended        string   `json:"recommended"`
	Versions           []string `json:"versions"`
	Action             string   `json:"action"`
	ActionLabel        string   `json:"action_label"`
	InstallPath        string   `json:"install_path"`
	EffectivePath      string   `json:"effective_path,omitempty"`
	Source             string   `json:"source"`
	SourceLabel        string   `json:"source_label"`
	ManagementLabel    string   `json:"management_label,omitempty"`
	PathConflict       bool     `json:"path_conflict"`
	PathConflictDetail string   `json:"path_conflict_detail,omitempty"`
	BackupRequired     bool     `json:"backup_required"`
	Allowed            bool     `json:"allowed"`
	DisabledCode       string   `json:"disabled_code,omitempty"`
	DisabledReason     string   `json:"disabled_reason,omitempty"`
	DaemonRunning      bool     `json:"daemon_running"`
	DaemonOwned        bool     `json:"daemon_owned"`
	DaemonBackend      string   `json:"daemon_backend,omitempty"`
	DaemonVersion      string   `json:"daemon_version,omitempty"`
	DaemonVersionKnown bool     `json:"daemon_version_known"`
	DaemonNeedsRestart bool     `json:"daemon_needs_restart"`
	OperationID        string   `json:"operation_id,omitempty"`
}

// CLIOperationResult is attached to a CLI operation so the drawer can show
// the outcome after the operation finishes.
type CLIOperationResult struct {
	OK                 bool        `json:"ok"`
	Action             string      `json:"action"`
	Version            string      `json:"version"`
	PreviousVersion    string      `json:"previous_version,omitempty"`
	Path               string      `json:"path,omitempty"`
	EffectivePath      string      `json:"effective_path,omitempty"`
	Source             string      `json:"source,omitempty"`
	Backup             string      `json:"backup,omitempty"`
	BackupStamp        string      `json:"backup_stamp,omitempty"`
	RolledBack         bool        `json:"rolled_back,omitempty"`
	RollbackOK         bool        `json:"rollback_ok,omitempty"`
	RecoveryRequired   bool        `json:"recovery_required,omitempty"`
	Error              string      `json:"error,omitempty"`
	CurrentVersion     string      `json:"current_version,omitempty"`
	CurrentVerified    bool        `json:"current_verified"`
	CurrentState       string      `json:"current_state,omitempty"`
	DaemonRunning      bool        `json:"daemon_running"`
	DaemonOwned        bool        `json:"daemon_owned"`
	DaemonBackend      string      `json:"daemon_backend,omitempty"`
	DaemonVersion      string      `json:"daemon_version,omitempty"`
	DaemonVersionKnown bool        `json:"daemon_version_known"`
	DaemonNeedsRestart bool        `json:"daemon_needs_restart"`
	Gate               VersionGate `json:"gate"`
}

// verifiedCLIVersionsSorted lists the verified versions newest first with
// stable releases preferred for the recommended slot.
func verifiedCLIVersionsSorted() []string {
	versions := append([]string(nil), VerifiedMulticaCLIVersions...)
	sorted := sortHarnessVersionsDesc(versions)
	stable := make([]string, 0, len(sorted))
	prerelease := make([]string, 0, len(sorted))
	for _, version := range sorted {
		if isPrereleaseVersion(version) {
			prerelease = append(prerelease, version)
		} else {
			stable = append(stable, version)
		}
	}
	return append(stable, prerelease...)
}

// recommendedCLIVersion returns the highest stable verified version.
func recommendedCLIVersion() string {
	for _, version := range verifiedCLIVersionsSorted() {
		if !isPrereleaseVersion(version) {
			return version
		}
	}
	if len(VerifiedMulticaCLIVersions) > 0 {
		return VerifiedMulticaCLIVersions[0]
	}
	return ""
}

func cliInstallDir(cfg Config) string {
	cfg = cfg.withDefaults()
	dir := strings.TrimSpace(cfg.CLIInstallDir)
	if dir == "" {
		dir = filepath.Join(cfg.Home, ".local", "bin")
	}
	return filepath.Clean(dir)
}

func cliInstallPath(cfg Config) string {
	return filepath.Join(cliInstallDir(cfg), "multica")
}

func cliSourceInfo(cfg Config, native bool) (code, label, management string) {
	if !native {
		return "container", "容器镜像", "更新容器镜像"
	}
	if strings.TrimSpace(cfg.CLIOfflineDir) != "" {
		return "offline", "离线安装包", "页面安装与管理"
	}
	return "online", "在线下载 · GitHub Releases", "页面安装与管理"
}

// cliTargetSnapshot captures the on-disk target and version stamp so the
// confirmation token is invalidated by external file changes.
type cliTargetSnapshot struct {
	InstallDir    string
	TargetPath    string
	StampPath     string
	TargetExists  bool
	TargetRegular bool
	TargetManaged bool
	TargetDigest  string
	StampExists   bool
	StampManaged  bool
	StampVersion  string
	StampDigest   string
}

func inspectCLITarget(installDir string) cliTargetSnapshot {
	installDir = filepath.Clean(installDir)
	snap := cliTargetSnapshot{
		InstallDir: installDir,
		TargetPath: filepath.Join(installDir, "multica"),
		StampPath:  filepath.Join(installDir, CLIVersionStampFile),
	}
	if info, err := os.Lstat(snap.TargetPath); err == nil {
		snap.TargetExists = true
		snap.TargetRegular = info.Mode().IsRegular()
		if snap.TargetRegular {
			if digest, hashErr := sha256File(snap.TargetPath); hashErr == nil {
				snap.TargetDigest = digest
			}
		}
	}
	if version, digest, ok := readCLIStamp(snap.StampPath); ok {
		snap.StampExists = true
		snap.StampVersion = version
		snap.StampDigest = digest
		if snap.TargetRegular && snap.TargetDigest != "" && digest == snap.TargetDigest {
			snap.TargetManaged = true
		}
	} else if _, err := os.Lstat(snap.StampPath); err == nil {
		snap.StampExists = true
	}
	return snap
}

func (s cliTargetSnapshot) signature() string {
	return fmt.Sprintf("%s|%s|%t:%t:%t:%s|%t:%t:%s:%s",
		s.InstallDir, s.TargetPath,
		s.TargetExists, s.TargetRegular, s.TargetManaged, s.TargetDigest,
		s.StampExists, s.StampManaged, s.StampVersion, s.StampDigest)
}

func cliRecommendedAction(gate VersionGate, recommended string) (action, label string) {
	status := gate.Status
	if status == "" {
		switch {
		case gate.Version == "" && strings.Contains(gate.Reason, "缺失"):
			status = "missing"
		case gate.Verified:
			status = "verified"
		case gate.Version != "":
			status = "unverified"
		default:
			status = "unreadable"
		}
	}
	switch status {
	case "missing":
		return CLIActionInstall, "可安装"
	case "verified", "unverified":
		if recommended == "" || gate.Version == "" {
			return CLIActionNone, "无法比较"
		}
		cmp := compareHarnessVersions(gate.Version, recommended)
		switch {
		case cmp == 0:
			return CLIActionNone, "已是推荐版本"
		case cmp < 0:
			return CLIActionUpgrade, "可升级"
		default:
			return CLIActionNone, "高于已验证清单"
		}
	default:
		return CLIActionNone, "无法确认版本"
	}
}

func (c *RuntimeController) cliReadOnlyBlock() (code, reason string) {
	c.mu.Lock()
	recoveryErr := c.cliRecoveryErr
	c.mu.Unlock()
	if recoveryErr != nil {
		return "recovery", "上次切换恢复未完成，已阻止写入；请按备份位置人工恢复后重启管理服务。"
	}
	if errors.Is(c.lockErr, ErrRuntimeLockBusy) {
		return "lock", "当前只读 · 运行锁已被占用；请等待其他操作结束，再重新检测。"
	}
	if c.lockErr != nil {
		return "readonly", "运行锁不可用，暂不可安装或升级。"
	}
	if err := c.recoveryErr(); err != nil {
		if errors.Is(err, ErrRuntimeProfileRecovery) {
			return "recovery", "profile 需要人工核对，暂不可安装或升级。"
		}
		return "recovery", "运行状态需要人工恢复，暂不可安装或升级。"
	}
	if c.stateErr != nil {
		return "readonly", "状态存储只读，暂不可安装或升级。"
	}
	if c.shutting.Load() {
		return "readonly", "管理服务正在停止，暂不可安装或升级。"
	}
	return "", ""
}

// buildCLIInfoView assembles the CLI management state with no side effects
// beyond reading the filesystem and the supplied probe/daemon views.
func (c *RuntimeController) buildCLIInfoView(gate VersionGate, daemon DaemonStatusView, sessionID string, webBusy bool) CLIInfoView {
	cfg := c.cfg
	native := cfg.NativeMode
	source, sourceLabel, management := cliSourceInfo(cfg, native)
	installDir := cliInstallDir(cfg)
	installPath := filepath.Join(installDir, "multica")
	versions := verifiedCLIVersionsSorted()
	recommended := recommendedCLIVersion()
	view := CLIInfoView{
		NativeMode:         native,
		Container:          !native,
		CurrentState:       gate.Status,
		CurrentVersion:     gate.Version,
		CurrentPath:        gate.Path,
		CurrentReason:      gate.Reason,
		Verified:           gate.Verified,
		Recommended:        recommended,
		Versions:           versions,
		InstallPath:        installPath,
		Source:             source,
		SourceLabel:        sourceLabel,
		ManagementLabel:    management,
		DaemonRunning:      daemon.Running,
		DaemonOwned:        daemon.Owned,
		DaemonBackend:      c.cfg.daemonBackend(),
		DaemonVersion:      daemon.Version,
		DaemonVersionKnown: daemon.Version != "",
	}
	if !native {
		view.CurrentState = "container"
		if view.CurrentVersion != "" {
			view.CurrentState = "present"
		}
		view.EffectivePath = gate.Path
		view.Action = CLIActionNone
		view.ActionLabel = "由镜像提供"
		view.DisabledCode = "container"
		view.DisabledReason = "容器部署 · CLI 由镜像提供。请在宿主机准备离线材料，然后重建镜像与容器。"
		return view
	}
	if view.CurrentState == "" {
		view.CurrentState = "missing"
	}
	view.CurrentUnverified = view.CurrentState == "unverified"
	// Compare the installed CLI version with the running daemon version on
	// every read so an idle drawer keeps showing the pending-restart state
	// after an upgrade until the daemon is actually restarted.
	view.DaemonNeedsRestart = daemon.Running && view.CurrentVersion != "" &&
		(!view.DaemonVersionKnown || daemon.Version != view.CurrentVersion)
	effective, conflict, conflictDetail := CLIPathConflict(cfg, installDir)
	view.EffectivePath = effective
	if effective == "" && view.CurrentState != "missing" && gate.Path != "" {
		view.EffectivePath = gate.Path
	}
	view.PathConflict = conflict
	view.PathConflictDetail = conflictDetail
	if conflict {
		view.EffectivePath = effective
	}
	target := inspectCLITarget(installDir)
	view.BackupRequired = target.TargetExists && !target.TargetManaged
	action, label := cliRecommendedAction(gate, recommended)
	view.Action = action
	view.ActionLabel = label
	if sessionID != "" && c.ops != nil {
		view.OperationID = c.ops.runningCLIForSession(sessionID)
	}
	if code, reason := c.cliReadOnlyBlock(); code != "" {
		view.Allowed = false
		view.DisabledCode = code
		view.DisabledReason = reason
		return view
	}
	if webBusy {
		view.Allowed = false
		view.DisabledCode = "busy"
		view.DisabledReason = "Web 管理服务正在升级，请稍后重新检测。"
		return view
	}
	if c.ops != nil && c.ops.cliOperationRunning() && view.OperationID == "" {
		view.Allowed = false
		view.DisabledCode = "busy"
		view.DisabledReason = "已有 multica CLI 操作正在进行，请稍后重新检测。"
		return view
	}
	if conflict {
		view.Allowed = false
		view.DisabledCode = "path_conflict"
		view.DisabledReason = "当前调用路径与安装位置不一致；请检查 MULTICA_CLI_PATH 或 PATH 优先级。调整后重新检测，外部文件不会被覆盖。"
		return view
	}
	switch view.CurrentState {
	case "timeout":
		view.Allowed = false
		view.DisabledCode = "probe_failed"
		view.DisabledReason = "CLI 版本检测超时，不能按未安装处理；请核查文件与执行权限后重新检测。"
		return view
	case "unreadable", "unrecognized":
		view.Allowed = false
		view.DisabledCode = "probe_failed"
		view.DisabledReason = "无法执行或识别当前 Multica CLI，不能按未安装处理；请核查文件与执行权限后重新检测。"
		return view
	}
	if target.TargetExists && !target.TargetRegular {
		view.Allowed = false
		view.DisabledCode = "path_conflict"
		view.DisabledReason = "安装位置存在非普通文件，拒绝覆盖。"
		return view
	}
	switch action {
	case CLIActionInstall, CLIActionUpgrade:
		view.Allowed = true
	case CLIActionNone:
		view.Allowed = false
		if label == "已是推荐版本" {
			view.DisabledCode = "up_to_date"
			view.DisabledReason = "已是推荐版本，无需升级。"
		} else if label == "高于已验证清单" {
			view.DisabledCode = "no_downgrade"
			view.DisabledReason = "当前版本高于已验证清单，暂不支持自动降级或覆盖；请等待兼容清单更新后重新检测。"
		} else {
			view.DisabledCode = "probe_failed"
			view.DisabledReason = "无法确认当前版本，暂不可安装或升级。"
		}
	}
	// An active operation for this session always keeps the action button
	// disabled, even when the freshly probed state would otherwise be
	// installable/upgradeable.
	if view.OperationID != "" {
		view.Allowed = false
		view.DisabledCode = "busy"
		view.DisabledReason = "已有 multica CLI 操作正在进行，请稍后查看进度。"
	}
	return view
}

// cliPlan is the server-resolved description of one install/upgrade request.
type cliPlan struct {
	Action            string
	Version           string
	CurrentState      string
	CurrentVersion    string
	CurrentUnverified bool
	CurrentPath       string
	EffectivePath     string
	InstallDir        string
	InstallPath       string
	Source            string
	SourceLabel       string
	Target            cliTargetSnapshot
	BackupRequired    bool
	BackupConsent     bool
	Daemon            DaemonStatusView
	Impacts           []string
	Warning           string
}

type cliPlanError struct {
	status  int
	message string
	code    string
}

func (e *cliPlanError) Error() string { return e.message }

func cliPlanFailure(status int, code, message string) *cliPlanError {
	return &cliPlanError{status: status, code: code, message: message}
}

// resolveCLIPlan validates an install/upgrade request against the live host
// state. It performs no writes and does not run any CLI command itself.
func (c *RuntimeController) resolveCLIPlan(gate VersionGate, daemon DaemonStatusView, action, version string, backupConsent, webBusy bool) (cliPlan, *cliPlanError) {
	cfg := c.cfg
	if !cfg.NativeMode {
		return cliPlan{}, cliPlanFailure(http.StatusForbidden, "container", "仅原生独立部署模式支持在 Web 安装或升级 multica CLI。")
	}
	if version == "" {
		version = recommendedCLIVersion()
	}
	if strings.TrimSpace(version) == "" {
		return cliPlan{}, cliPlanFailure(http.StatusBadRequest, "bad_version", "未指定 multica CLI 版本。")
	}
	if !cliVersionPattern.MatchString(version) {
		return cliPlan{}, cliPlanFailure(http.StatusBadRequest, "bad_version", "multica CLI 版本格式无效。")
	}
	if !isVerifiedMulticaCLIVersion(version) {
		return cliPlan{}, cliPlanFailure(http.StatusBadRequest, "bad_version", "multica CLI 版本不在已验证版本清单内，拒绝安装。")
	}
	switch action {
	case "":
		if gate.Version == "" {
			action = CLIActionInstall
		} else {
			action = CLIActionUpgrade
		}
	case CLIActionInstall, CLIActionUpgrade:
	default:
		return cliPlan{}, cliPlanFailure(http.StatusBadRequest, "bad_action", "不支持的 multica CLI 操作。")
	}
	if code, reason := c.cliReadOnlyBlock(); code != "" {
		return cliPlan{}, cliPlanFailure(http.StatusConflict, code, reason)
	}
	if webBusy {
		return cliPlan{}, cliPlanFailure(http.StatusConflict, "busy", "Web 管理服务正在升级，请稍后重试。")
	}
	if c.ops != nil && c.ops.cliOperationRunning() {
		return cliPlan{}, cliPlanFailure(http.StatusConflict, "busy", "已有 multica CLI 操作正在进行，请稍后重试。")
	}
	installDir := cliInstallDir(cfg)
	installPath := filepath.Join(installDir, "multica")
	effective, conflict, conflictDetail := CLIPathConflict(cfg, installDir)
	if conflict {
		return cliPlan{}, cliPlanFailure(http.StatusConflict, "path_conflict", "当前调用路径与安装位置不一致："+conflictDetail)
	}
	if effective == "" && gate.Path != "" {
		effective = gate.Path
	}
	source, sourceLabel, _ := cliSourceInfo(cfg, true)
	target := inspectCLITarget(installDir)
	if target.TargetExists && !target.TargetRegular {
		return cliPlan{}, cliPlanFailure(http.StatusConflict, "path_conflict", "安装位置存在非普通文件，拒绝覆盖。")
	}
	status := gate.Status
	if status == "" {
		switch {
		case gate.Version == "" && strings.Contains(gate.Reason, "缺失"):
			status = "missing"
		case gate.Verified:
			status = "verified"
		case gate.Version != "":
			status = "unverified"
		default:
			status = "unreadable"
		}
	}
	switch status {
	case "missing":
		if action != CLIActionInstall {
			return cliPlan{}, cliPlanFailure(http.StatusConflict, "not_installed", "尚未安装 Multica CLI，请使用安装操作。")
		}
	case "timeout", "unreadable", "unrecognized":
		return cliPlan{}, cliPlanFailure(http.StatusConflict, "probe_failed", "无法确认当前 Multica CLI 版本，不能执行写入；请核查文件与执行权限后重新检测。")
	case "verified", "unverified":
		if action != CLIActionUpgrade {
			return cliPlan{}, cliPlanFailure(http.StatusConflict, "already_installed", "Multica CLI 已安装，请使用升级操作。")
		}
		cmp := compareHarnessVersions(version, gate.Version)
		if cmp == 0 {
			return cliPlan{}, cliPlanFailure(http.StatusConflict, "up_to_date", "当前已是该版本，无需操作。")
		}
		if cmp < 0 {
			return cliPlan{}, cliPlanFailure(http.StatusConflict, "no_downgrade", "禁止自动降级或覆盖现有更高版本。")
		}
	default:
		return cliPlan{}, cliPlanFailure(http.StatusConflict, "probe_failed", "无法确认当前 Multica CLI 版本，暂不可安装或升级。")
	}
	plan := cliPlan{
		Action:            action,
		Version:           version,
		CurrentState:      status,
		CurrentVersion:    gate.Version,
		CurrentUnverified: status == "unverified",
		CurrentPath:       gate.Path,
		EffectivePath:     effective,
		InstallDir:        installDir,
		InstallPath:       installPath,
		Source:            source,
		SourceLabel:       sourceLabel,
		Target:            target,
		BackupRequired:    target.TargetExists && !target.TargetManaged,
		BackupConsent:     backupConsent,
		Daemon:            daemon,
	}
	plan.Impacts, plan.Warning = cliPlanImpacts(plan)
	return plan, nil
}

func cliPlanImpacts(plan cliPlan) ([]string, string) {
	if plan.Action == CLIActionInstall {
		impacts := []string{
			"校验安装包后写入目标目录。",
			"安装后核对 CLI 版本和实际调用路径。",
			"保留连接配置与默认工作区。",
		}
		if plan.BackupRequired {
			impacts = append([]string{"目标位置已有非托管文件，确认后先备份再替换。"}, impacts...)
		}
		if plan.Daemon.Running {
			return impacts, "后台服务不会自动重启：服务将继续运行当前版本。请在任务结束后单独重启，以免中断正在运行的任务。"
		}
		return impacts, "安装后后台服务保持停止；验证通过后，可按原流程登录并启动服务。"
	}
	impacts := []string{
		"切换前备份原文件和版本记录，核对失败时尝试恢复。",
		"保留连接配置、凭据和默认工作区。",
		"后续 CLI 命令可能使用新版本。",
	}
	warning := "后台服务不会自动重启：服务将继续运行当前版本。请在任务结束后单独重启，以免中断正在运行的任务。"
	if !plan.Daemon.Running {
		warning = "后台服务未运行，升级后保持停止，不会自动启动。"
	}
	if plan.CurrentUnverified {
		impacts = append([]string{"当前版本未通过 Web 登录兼容性验证，升级后将切换到已验证版本。"}, impacts...)
	}
	return impacts, warning
}

func cliConfirmPayload(plan cliPlan) string {
	consent := "0"
	if plan.BackupConsent {
		consent = "1"
	}
	return fmt.Sprintf("a=%s;v=%s;s=%s;i=%s;e=%s;c=%s:%s;t=%s;b=%s",
		plan.Action, plan.Version, plan.Source, plan.InstallPath, plan.EffectivePath,
		plan.CurrentState, plan.CurrentVersion, plan.Target.signature(), consent)
}

type cliPayloadData struct {
	Action        string
	Version       string
	Source        string
	InstallPath   string
	EffectivePath string
	CurrentState  string
	CurrentVer    string
	TargetSig     string
	Consent       bool
}

func parseCLIConfirmPayload(payload string) (cliPayloadData, bool) {
	out := cliPayloadData{}
	for _, part := range strings.Split(payload, ";") {
		idx := strings.IndexByte(part, '=')
		if idx <= 0 {
			continue
		}
		key, value := part[:idx], part[idx+1:]
		switch key {
		case "a":
			out.Action = value
		case "v":
			out.Version = value
		case "s":
			out.Source = value
		case "i":
			out.InstallPath = value
		case "e":
			out.EffectivePath = value
		case "c":
			if pos := strings.IndexByte(value, ':'); pos >= 0 {
				out.CurrentState = value[:pos]
				out.CurrentVer = value[pos+1:]
			}
		case "t":
			out.TargetSig = value
		case "b":
			out.Consent = value == "1"
		}
	}
	if out.Action == "" || out.Version == "" {
		return cliPayloadData{}, false
	}
	return out, true
}

// CLI prepare/response wire types.
type cliPrepareRequest struct {
	Action        string `json:"action"`
	Version       string `json:"version"`
	BackupConsent bool   `json:"backup_consent"`
}

type cliPreparePreview struct {
	Action             string   `json:"action"`
	ActionLabel        string   `json:"action_label"`
	Version            string   `json:"version"`
	CurrentState       string   `json:"current_state"`
	CurrentVersion     string   `json:"current_version,omitempty"`
	CurrentPath        string   `json:"current_path,omitempty"`
	CurrentUnverified  bool     `json:"current_unverified,omitempty"`
	EffectivePath      string   `json:"effective_path,omitempty"`
	InstallPath        string   `json:"install_path"`
	Source             string   `json:"source"`
	SourceLabel        string   `json:"source_label"`
	BackupRequired     bool     `json:"backup_required"`
	BackupConsent      bool     `json:"backup_consent"`
	DaemonRunning      bool     `json:"daemon_running"`
	DaemonOwned        bool     `json:"daemon_owned"`
	DaemonBackend      string   `json:"daemon_backend,omitempty"`
	DaemonVersion      string   `json:"daemon_version,omitempty"`
	DaemonVersionKnown bool     `json:"daemon_version_known"`
	Impacts            []string `json:"impacts"`
	Warning            string   `json:"warning,omitempty"`
}

func cliPreviewFromPlan(plan cliPlan, daemon DaemonStatusView) cliPreparePreview {
	label := "可安装"
	if plan.Action == CLIActionUpgrade {
		if plan.CurrentUnverified {
			label = "可升级（当前版本未验证）"
		} else {
			label = "可升级"
		}
	}
	return cliPreparePreview{
		Action:             plan.Action,
		ActionLabel:        label,
		Version:            plan.Version,
		CurrentState:       plan.CurrentState,
		CurrentVersion:     plan.CurrentVersion,
		CurrentPath:        plan.CurrentPath,
		CurrentUnverified:  plan.CurrentUnverified,
		EffectivePath:      plan.EffectivePath,
		InstallPath:        plan.InstallPath,
		Source:             plan.Source,
		SourceLabel:        plan.SourceLabel,
		BackupRequired:     plan.BackupRequired,
		BackupConsent:      plan.BackupConsent,
		DaemonRunning:      daemon.Running,
		DaemonOwned:        daemon.Owned,
		DaemonBackend:      plan.DaemonBackend(),
		DaemonVersion:      daemon.Version,
		DaemonVersionKnown: daemon.Version != "",
		Impacts:            plan.Impacts,
		Warning:            plan.Warning,
	}
}

// DaemonBackend returns the configured daemon backend label for the plan.
func (p cliPlan) DaemonBackend() string {
	if p.Daemon.State == "" && !p.Daemon.Running {
		return ""
	}
	if p.Daemon.Owned {
		return "managed"
	}
	return "external"
}

// save/load for plan target signature comparisons
func (c *RuntimeController) cliBinding(ctx confirmContext, session sessionRecord, plan cliPlan) ConfirmBinding {
	return ctx.binding(session, CLIConfirmAction, cliConfirmPayload(plan))
}

// StartCLIOperationOwned starts an asynchronous four-step CLI install/upgrade
// while the caller already holds the write lock through ConfirmManager.Consume.
func (m *OperationManager) StartCLIOperationOwned(sessionID string, plan cliPlan, release func()) (*Operation, error) {
	m.mu.Lock()
	if m.cliRunning {
		m.mu.Unlock()
		return nil, errors.New("已有 multica CLI 操作正在进行，请稍后重试。")
	}
	m.cliRunning = true
	m.mu.Unlock()
	kind := "cli_install"
	if plan.Action == CLIActionUpgrade {
		kind = "cli_upgrade"
	}
	op, err := func() (*Operation, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		op, newErr := m.newOperationLocked(kind, sessionID)
		if newErr != nil {
			return nil, newErr
		}
		op.Steps = []OperationStep{
			{Step: 1, Name: "准备", Status: "pending"},
			{Step: 2, Name: "校验", Status: "pending"},
			{Step: 3, Name: "切换", Status: "pending"},
			{Step: 4, Name: "核对生效", Status: "pending"},
		}
		if m.latestCLI == nil {
			m.latestCLI = make(map[string]string)
		}
		m.latestCLI[sessionID] = op.ID
		return op, nil
	}()
	if err != nil {
		m.mu.Lock()
		m.cliRunning = false
		m.mu.Unlock()
		return nil, err
	}
	copied := *op
	copied.Steps = cloneOperationSteps(op.Steps)
	go m.runCLIOperation(op.ID, plan, release)
	return &copied, nil
}

func (m *OperationManager) cliOperationRunning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cliRunning
}

func (m *OperationManager) runningCLIForSession(sessionID string) string {
	if sessionID == "" {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	id := m.latestCLI[sessionID]
	if id == "" {
		return ""
	}
	if op, ok := m.operations[id]; ok && op.Status == "running" {
		return id
	}
	return ""
}

func (m *OperationManager) finishCLI(opID string) {
	m.mu.Lock()
	m.cliRunning = false
	m.mu.Unlock()
}

func cliFailureNextStep(detail string) string {
	switch {
	case strings.Contains(detail, "SHA-256"), strings.Contains(detail, "校验"):
		return "请检查安装包来源，重新检测后再试。"
	case strings.Contains(detail, "路径"), strings.Contains(detail, "不一致"):
		return "请检查 MULTICA_CLI_PATH 或 PATH 优先级后重新检测。"
	case strings.Contains(detail, "恢复") && strings.Contains(detail, "未完成"):
		return "请按备份位置人工核对并恢复文件，然后重启管理服务。"
	default:
		return "请重新检测本机状态后再试。"
	}
}

func (m *OperationManager) runCLIOperation(opID string, plan cliPlan, release func()) {
	defer release()
	c := m.controller
	stepByKey := map[string]int{"prepare": 1, "verify": 2, "switch": 3, "verify_effective": 4}
	lastStep := 0
	progress := func(step, status, detail string) {
		idx, ok := stepByKey[step]
		if !ok {
			return
		}
		if status == "running" {
			lastStep = idx
		}
		now := m.now().UTC().Format(time.RFC3339Nano)
		m.updateOperation(opID, func(op *Operation) {
			for i := range op.Steps {
				if op.Steps[i].Step != idx {
					continue
				}
				op.Steps[i].Status = status
				op.Steps[i].Detail = sanitizeStepText(detail)
				op.Steps[i].At = now
				if status == "failed" {
					op.Steps[i].Failure = &FailureInfo{
						Class:    "CLI 更新失败",
						Reason:   sanitizeStepText(detail),
						NextStep: cliFailureNextStep(detail),
					}
				}
			}
		})
	}
	ctx, cancel := context.WithTimeout(c.rootContext(), 10*time.Minute)
	defer cancel()
	options := InstallCLIOptions{
		Version:       plan.Version,
		InstallDir:    plan.InstallDir,
		TrustedSHA256: c.cfg.CLITrustedSHA256,
		Progress:      progress,
	}
	installResult, installErr := InstallMulticaCLI(ctx, c.cfg, options)
	gate := c.refreshVersionGate()
	daemon := c.daemon.StatusView()
	// The daemon is intentionally never restarted or started here. It keeps
	// running whatever version it was launched with.
	opResult := &CLIOperationResult{
		OK:                 installErr == nil,
		Action:             plan.Action,
		Version:            plan.Version,
		PreviousVersion:    plan.CurrentVersion,
		Path:               installResult.Path,
		EffectivePath:      installResult.EffectivePath,
		Source:             installResult.Source,
		Backup:             installResult.Backup,
		BackupStamp:        installResult.BackupStamp,
		RolledBack:         installResult.RolledBack,
		RollbackOK:         installResult.RollbackOK,
		RecoveryRequired:   installResult.RecoveryRequire,
		CurrentVersion:     gate.Version,
		CurrentVerified:    gate.Verified,
		CurrentState:       gate.Status,
		DaemonRunning:      daemon.Running,
		DaemonOwned:        daemon.Owned,
		DaemonBackend:      c.cfg.daemonBackend(),
		DaemonVersion:      daemon.Version,
		DaemonVersionKnown: daemon.Version != "",
		Gate:               gate,
	}
	if installResult.Path == "" {
		opResult.Path = plan.InstallPath
	}
	if opResult.Source == "" {
		opResult.Source = plan.Source
	}
	if daemon.Running {
		opResult.DaemonNeedsRestart = daemon.Version == "" || daemon.Version != plan.Version
	}
	if installErr != nil {
		detail := sanitizeStepText(installErr.Error())
		opResult.Error = detail
		if installResult.RecoveryRequire {
			c.setCLIRecovery(installErr)
		}
		message := "升级失败；请检查原因后重新检测。"
		if plan.Action == CLIActionInstall {
			message = "安装失败；未写入新版本，请检查原因后重新检测。"
		}
		if installResult.RolledBack && installResult.RollbackOK {
			if plan.Action == CLIActionInstall {
				message = "安装失败；已清理本次产物，原状态未改变。"
			} else {
				message = "升级失败；已恢复原版本，请检查原因后重新检测。"
			}
		}
		if installResult.RecoveryRequire {
			message = "切换失败且恢复未完成，已阻止后续写入；请按备份位置人工恢复后重启管理服务。"
		}
		now := m.now().UTC().Format(time.RFC3339Nano)
		m.updateOperation(opID, func(op *Operation) {
			if lastStep == 0 {
				lastStep = 1
			}
			for i := range op.Steps {
				step := &op.Steps[i]
				if step.Step == lastStep {
					step.Status = "failed"
					step.Detail = detail
					step.At = now
					step.Failure = &FailureInfo{Class: "CLI 更新失败", Reason: detail, NextStep: cliFailureNextStep(detail)}
				} else if step.Status == "pending" || step.Status == "running" {
					step.Status = "skipped"
					step.Detail = "未执行"
					step.At = now
				}
			}
			op.Status = "failed"
			op.Message = message
			op.CLI = opResult
		})
		m.finishCLI(opID)
		return
	}
	message := "Multica CLI 已升级至 v" + plan.Version + "。"
	if plan.Action == CLIActionInstall {
		message = "Multica CLI 已安装至 v" + plan.Version + "。"
	}
	if daemon.Running {
		message += " 后台服务仍在运行原版本，未自动重启；请在任务结束后单独确认重启。"
	} else if plan.Action == CLIActionInstall {
		message += " 后台服务保持停止。"
	}
	now := m.now().UTC().Format(time.RFC3339Nano)
	m.updateOperation(opID, func(op *Operation) {
		for i := range op.Steps {
			if op.Steps[i].Status == "running" || op.Steps[i].Status == "pending" {
				op.Steps[i].Status = "success"
				op.Steps[i].At = now
			}
		}
		op.Status = "success"
		op.Message = message
		op.CLI = opResult
	})
	m.finishCLI(opID)
}

func (s *Server) cliWebUpgradeBusy() bool {
	return s.updates != nil && s.updates.upgradingActive()
}

// handleCLIVersions probes the live CLI and daemon state for the management
// drawer. GET requires only the admin session.
func (s *Server) handleCLIVersions(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	gate := s.runtime.refreshVersionGate()
	daemon := s.runtime.daemon.StatusView()
	view := s.runtime.buildCLIInfoView(gate, daemon, session.id, s.cliWebUpgradeBusy())
	writeJSON(w, http.StatusOK, view)
}

// handleCLIPrepare validates a requested CLI install/upgrade and issues a
// five-minute one-time confirmation token bound to the current state.
func (s *Server) handleCLIPrepare(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	if !s.cfg.NativeMode {
		writeJSONError(w, http.StatusForbidden, "仅原生独立部署模式支持在 Web 安装或升级 multica CLI。")
		return
	}
	var req cliPrepareRequest
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	gate := s.runtime.refreshVersionGate()
	daemon := s.runtime.daemon.StatusView()
	plan, planErr := s.runtime.resolveCLIPlan(gate, daemon, strings.TrimSpace(req.Action), strings.TrimSpace(req.Version), req.BackupConsent, s.cliWebUpgradeBusy())
	if planErr != nil {
		writeJSON(w, planErr.status, map[string]any{"error": planErr.message, "code": planErr.code})
		return
	}
	preview := cliPreviewFromPlan(plan, daemon)
	if plan.BackupRequired && !plan.BackupConsent {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":              true,
			"confirm_token":   "",
			"backup_required": true,
			"preview":         preview,
		})
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法确认 CLI 变更。")
		return
	}
	token, err := s.confirm.Issue(s.runtime.cliBinding(ctx, session, plan))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":              true,
		"confirm_token":   token,
		"backup_required": plan.BackupRequired,
		"preview":         preview,
	})
}
