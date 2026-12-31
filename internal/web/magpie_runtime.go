package web

import (
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	MagpieStateUnconfigured = "unconfigured"
	MagpieStateInherited    = "inherited"
	MagpieStateTakeover     = "takeover"
	MagpieStateDisabled     = "disabled"
	MagpieStateRecovery     = "manual_recovery"

	MagpieTakeoverNoScopeText             = "已接管 Magpie。目前还没有已确认的同步范围，工具配置不会被改动。"
	MagpieClaudeStartupSkipText           = "启动时的自动配置没有写入 Claude 的密钥，因为它会以明文保存。需要时请在配置同步中预览并确认写入。"
	MagpieClaudeStartupSkipPrefix         = "启动时的自动配置没有写入 Claude 的密钥，因为它会以明文保存。需要时请在"
	MagpieClaudeStartupSkipSuffix         = "中预览并确认写入。"
	MagpieClaudeStartupAddressInvalidText = "启动时的自动配置没有写入 Claude 的密钥，因为它会以明文保存。需要写入时，请部署者修改 MAGPIE_BASE_URL，改用可经代理访问的地址后再同步。"
	MagpieClearImpactText                 = "删除页面保存的 Magpie 地址和密钥，并停止管理 Magpie。已经写入工具配置的内容不会被改动，之后启动时不再自动配置工具。"
	MagpieRestoreImpactText               = "改回使用容器环境变量里的 Magpie 地址和密钥。恢复后会立即按环境变量自动配置工具，Claude 的密钥除外。"
	MagpieAddressChangeText               = "保存后，原来的密钥不再使用，查询结果和模型列表会被清除。"
	MagpieReadOnlyTag                     = "只读"
	MagpieReadOnlyNote                    = "只读密钥只能查看信息和用量，不能用于同步"
	MagpieNoLimitsText                    = "未设额度限制"
	MagpieUnknownText                     = "未知"
)

type MagpieStatusView struct {
	State          string `json:"state"`
	Label          string `json:"label"`
	Reason         string `json:"reason,omitempty"`
	NextStep       string `json:"next_step,omitempty"`
	RecoveryAction string `json:"recovery_action,omitempty"`
	Mode           string `json:"mode"`
	LockHeld       bool   `json:"lock_held"`
	LockMessage    string `json:"lock_message,omitempty"`
	ManualRecovery bool   `json:"manual_recovery"`
	Blocked        bool   `json:"blocked"`
	BlockedReason  string `json:"blocked_reason,omitempty"`
}

type MagpieSavedView struct {
	Configured        bool   `json:"configured"`
	Target            string `json:"target,omitempty"`
	Credential        string `json:"credential"`
	CredentialVersion int64  `json:"credential_version,omitempty"`
}

type MagpieEffectiveView struct {
	Active        bool   `json:"active"`
	Source        string `json:"source"`
	Target        string `json:"target,omitempty"`
	KeyConfigured bool   `json:"key_configured"`
}

type MagpiePageView struct {
	NativeMode           bool                    `json:"-"`
	Status               MagpieStatusView        `json:"status"`
	Mode                 string                  `json:"mode"`
	Target               string                  `json:"target,omitempty"`
	TargetInput          string                  `json:"target_input,omitempty"`
	KeyConfigured        bool                    `json:"key_configured"`
	KeySource            string                  `json:"key_source"`
	Saved                MagpieSavedView         `json:"saved"`
	Effective            MagpieEffectiveView     `json:"effective"`
	AllowedTargets       []string                `json:"allowed_targets"`
	AllowedTargetsSet    bool                    `json:"allowed_targets_set"`
	StateError           string                  `json:"state_error,omitempty"`
	NoSyncScopeText      string                  `json:"no_sync_scope_text,omitempty"`
	GoSync               bool                    `json:"go_sync,omitempty"`
	ClaudeStartupSkipped bool                    `json:"claude_startup_skipped"`
	ClaudeStartupText    string                  `json:"claude_startup_text,omitempty"`
	ClaudeStartupPrefix  string                  `json:"-"`
	ClaudeStartupSuffix  string                  `json:"-"`
	ClaudeStartupLink    bool                    `json:"-"`
	ReadOnlyTag          string                  `json:"read_only_tag,omitempty"`
	ReadOnlyNote         string                  `json:"read_only_note,omitempty"`
	AutoRefresh          bool                    `json:"auto_refresh,omitempty"`
	Query                *MagpieQueryView        `json:"query,omitempty"`
	QueryFailure         *FailureInfo            `json:"query_failure,omitempty"`
	Models               *MagpieModelsView       `json:"models,omitempty"`
	ModelsFailure        *FailureInfo            `json:"models_failure,omitempty"`
	MCPDirectory         *MagpieMCPDirectoryView `json:"mcp_directory,omitempty"`
	MCPDirectoryFailure  *FailureInfo            `json:"mcp_directory_failure,omitempty"`
	MCPHub               *MagpieMCPHubView       `json:"mcp_hub,omitempty"`
	MCPHubFailure        *FailureInfo            `json:"mcp_hub_failure,omitempty"`
	// StartupRender is filled by the Web startup rendering path (C-2).
	StartupRender *MagpieStartupRenderView `json:"startup_render,omitempty"`
}

// StatusBannerTitle returns the single action-needed banner title for the
// status area, or empty when no banner should be shown.
func (v MagpiePageView) StatusBannerTitle() string {
	if v.Status.ManualRecovery {
		return "需人工恢复"
	}
	if v.Status.LockHeld {
		return "另一个入口持有运行锁"
	}
	return ""
}

// StatusBannerBody returns the banner description. The lock prompt keeps the
// existing wording but drops the duplicated leading title phrase.
func (v MagpiePageView) StatusBannerBody() string {
	if v.Status.ManualRecovery {
		return recoveryBannerBody(v.Status.BlockedReason, v.Status.RecoveryAction)
	}
	if v.Status.LockHeld {
		message := strings.TrimSpace(v.Status.LockMessage)
		if message == "" {
			return "当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。"
		}
		if trimmed := strings.TrimSpace(strings.TrimPrefix(message, "另一个入口持有运行锁；")); trimmed != "" {
			return trimmed
		}
		return message
	}
	return ""
}

func sentenceWithPeriod(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasSuffix(value, "。") || strings.HasSuffix(value, "！") || strings.HasSuffix(value, "？") {
		return value
	}
	return value + "。"
}

// recoveryBannerBody composes a manual-recovery banner from its reason and
// action, normalizing sentence punctuation so neither a duplicate period nor a
// missing one is rendered.
func recoveryBannerBody(reason, action string) string {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "运行状态需要人工恢复"
	}
	action = strings.TrimSpace(action)
	body := sentenceWithPeriod(reason)
	if action != "" {
		body += sentenceWithPeriod(action)
	}
	return body
}

func joinStatusSentences(parts ...string) string {
	var builder strings.Builder
	written := make([]string, 0, len(parts))
	for _, part := range parts {
		part = sentenceWithPeriod(part)
		if part == "" {
			continue
		}
		duplicate := false
		for _, existing := range written {
			if existing == part || strings.Contains(existing, part) || strings.Contains(part, existing) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		written = append(written, part)
		builder.WriteString(part)
	}
	return builder.String()
}

func (v MagpiePageView) statusLineDuplicatesBanner(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" || v.StatusBannerTitle() == "" {
		return false
	}
	if strings.Contains(v.StatusBannerBody(), line) {
		return true
	}
	if v.Status.ManualRecovery {
		return line == strings.TrimSpace(v.Status.BlockedReason) || line == strings.TrimSpace(v.Status.RecoveryAction)
	}
	if v.Status.LockHeld {
		return strings.Contains(v.Status.LockMessage, line)
	}
	return false
}

// ShowStartupRender suppresses startup result panels while an action-needed
// banner explains the same condition. Success/running lines are notifications,
// not failure boxes, and stay visible.
func (v MagpiePageView) ShowStartupRender() bool {
	if v.StartupRender == nil {
		return false
	}
	if v.StatusBannerTitle() == "" {
		return true
	}
	switch v.StartupRender.Status {
	case magpieStartupStatusFailed, magpieStartupStatusPartial, magpieStartupStatusPending:
		return false
	default:
		return true
	}
}

// ShowClaudeStartupHint hides the Claude startup note while a manual-recovery
// or lock-held banner is present: both states make the page read-only, so the
// note's invitation to confirm the plaintext write in tool sync cannot be
// carried out.
func (v MagpiePageView) ShowClaudeStartupHint() bool {
	if !v.ClaudeStartupSkipped {
		return false
	}
	return v.StatusBannerTitle() == ""
}

func (v MagpiePageView) ShowStartupFailedBox() bool {
	return v.ShowStartupRender() && v.StartupRender != nil && v.StartupRender.Status == magpieStartupStatusFailed
}

func (v MagpiePageView) ShowStartupPartialBox() bool {
	return v.ShowStartupRender() && v.StartupRender != nil && v.StartupRender.Status == magpieStartupStatusPartial
}

func (v MagpiePageView) ShowStatusReason() bool {
	line := strings.TrimSpace(v.Status.Reason)
	if line == "" || v.statusLineDuplicatesBanner(line) {
		return false
	}
	return !v.ShowStartupFailedBox() && !v.ShowStartupPartialBox()
}

func (v MagpiePageView) ShowStatusNextStep() bool {
	line := strings.TrimSpace(v.Status.NextStep)
	if line == "" || v.statusLineDuplicatesBanner(line) {
		return false
	}
	return !v.ShowStartupPartialBox()
}

// MergedStatusLine combines the status reason and next step into one gray line
// below a partial startup panel; the panel already carries its own next step.
func (v MagpiePageView) MergedStatusLine() string {
	if !v.ShowStartupPartialBox() {
		return ""
	}
	return joinStatusSentences(v.Status.Reason, v.Status.NextStep)
}

func (v MagpiePageView) ShowMergedStatusLine() bool {
	return v.MergedStatusLine() != ""
}

// HasStatusContent reports whether the status body has anything to show; the
// page hides the whole block when it is empty.
func (v MagpiePageView) HasStatusContent() bool {
	return v.StatusBannerTitle() != "" ||
		v.ShowStartupRender() ||
		v.ShowStatusReason() ||
		strings.TrimSpace(v.NoSyncScopeText) != "" ||
		v.ShowStatusNextStep() ||
		v.ShowMergedStatusLine() ||
		v.ShowClaudeStartupHint() ||
		strings.TrimSpace(v.ReadOnlyTag) != ""
}

type MagpieStartupRenderView struct {
	Status  string       `json:"status,omitempty"`
	Detail  string       `json:"detail,omitempty"`
	Failure *FailureInfo `json:"failure,omitempty"`
	At      string       `json:"at,omitempty"`
}

type magpieCacheBinding struct {
	Mode              string
	Target            string
	CredentialVersion int64
	KeyHash           string
}

type magpieQueryCache struct {
	Binding magpieCacheBinding
	View    *MagpieQueryView
	Failure *FailureInfo
}

type magpieModelsCache struct {
	Binding      magpieCacheBinding
	View         *MagpieModelsView
	RenderModels []render.Model
	Failure      *FailureInfo
}

// magpieModelsSnapshot is a single-lock view of the cached model result so
// callers never mix fields from different refresh outcomes.
type magpieModelsSnapshot struct {
	View         *MagpieModelsView
	RenderModels []render.Model
	Failure      *FailureInfo
}

type magpieMCPDirectoryCache struct {
	Binding magpieCacheBinding
	View    *MagpieMCPDirectoryView
	Failure *FailureInfo
}

type magpieMCPHubCache struct {
	Binding magpieCacheBinding
	View    *MagpieMCPHubView
	Failure *FailureInfo
}

type MagpieSavePreview struct {
	NormalizedBefore string `json:"normalized_before"`
	NormalizedAfter  string `json:"normalized_after"`
	AddressChanged   bool   `json:"address_changed"`
	RequiresKey      bool   `json:"requires_key"`
	TargetValid      bool   `json:"target_valid"`
	Error            string `json:"error,omitempty"`
	Suggestion       string `json:"suggestion,omitempty"`
}

type MagpieSaveInput struct {
	Target string
	APIKey string
}

type magpieResolvedBinding struct {
	Binding magpieCacheBinding
	Target  CredentialTarget
	Key     string
	Mode    string
}

func magpieModeOf(snapshot State) string {
	mode := snapshot.Connections.Magpie.Mode
	if mode == "" {
		return ConnectionModeInherited
	}
	return mode
}

func magpieConfirmMode(snapshot State) string {
	return "magpie:" + magpieModeOf(snapshot)
}

func (c *RuntimeController) magpieClearResults() {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	c.magpieQueryCache = nil
	c.magpieModelsCache = nil
	c.magpieMCPDirectoryCache = nil
	c.magpieMCPHubCache = nil
}

func (c *RuntimeController) magpieCachedQuery(binding magpieCacheBinding) (*MagpieQueryView, *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	if c.magpieQueryCache == nil || c.magpieQueryCache.Binding != binding {
		return nil, nil
	}
	return c.magpieQueryCache.View, c.magpieQueryCache.Failure
}

func (c *RuntimeController) magpieCachedModels(binding magpieCacheBinding) (*MagpieModelsView, *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	if c.magpieModelsCache == nil || c.magpieModelsCache.Binding != binding {
		return nil, nil
	}
	return c.magpieModelsCache.View, c.magpieModelsCache.Failure
}

func (c *RuntimeController) magpieCachedRenderModels(binding magpieCacheBinding) ([]render.Model, *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	if c.magpieModelsCache == nil || c.magpieModelsCache.Binding != binding {
		return nil, nil
	}
	return copyRenderModelsPreserveEmpty(c.magpieModelsCache.RenderModels), c.magpieModelsCache.Failure
}

func (c *RuntimeController) magpieModelsSnapshot(binding magpieCacheBinding) magpieModelsSnapshot {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	if c.magpieModelsCache == nil || c.magpieModelsCache.Binding != binding {
		return magpieModelsSnapshot{}
	}
	return magpieModelsSnapshot{
		View:         c.magpieModelsCache.View,
		RenderModels: copyRenderModelsPreserveEmpty(c.magpieModelsCache.RenderModels),
		Failure:      c.magpieModelsCache.Failure,
	}
}

func (c *RuntimeController) magpieCachedMCPDirectory(binding magpieCacheBinding) (*MagpieMCPDirectoryView, *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	if c.magpieMCPDirectoryCache == nil || c.magpieMCPDirectoryCache.Binding != binding {
		return nil, nil
	}
	return c.magpieMCPDirectoryCache.View, c.magpieMCPDirectoryCache.Failure
}

func (c *RuntimeController) magpieCachedMCPHub(binding magpieCacheBinding) (*MagpieMCPHubView, *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	if c.magpieMCPHubCache == nil || c.magpieMCPHubCache.Binding != binding {
		return nil, nil
	}
	return c.magpieMCPHubCache.View, c.magpieMCPHubCache.Failure
}

func (c *RuntimeController) magpieSetMCPDirectoryResult(binding magpieCacheBinding, view *MagpieMCPDirectoryView, failure *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	c.magpieMCPDirectoryCache = &magpieMCPDirectoryCache{Binding: binding, View: view, Failure: failure}
}

func (c *RuntimeController) magpieSetMCPHubResult(binding magpieCacheBinding, view *MagpieMCPHubView, failure *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	c.magpieMCPHubCache = &magpieMCPHubCache{Binding: binding, View: view, Failure: failure}
}

func (c *RuntimeController) magpieSetQueryResult(binding magpieCacheBinding, view *MagpieQueryView, failure *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	c.magpieQueryCache = &magpieQueryCache{Binding: binding, View: view, Failure: failure}
}

func (c *RuntimeController) magpieSetModelsResult(binding magpieCacheBinding, view *MagpieModelsView, failure *FailureInfo) {
	c.magpieSetModelsResultWithRender(binding, view, nil, failure)
}

func (c *RuntimeController) magpieSetModelsResultWithRender(binding magpieCacheBinding, view *MagpieModelsView, renderModels []render.Model, failure *FailureInfo) {
	c.magpieMu.Lock()
	defer c.magpieMu.Unlock()
	c.magpieModelsCache = &magpieModelsCache{
		Binding:      binding,
		View:         view,
		RenderModels: copyRenderModelsPreserveEmpty(renderModels),
		Failure:      failure,
	}
}

func copyRenderModelsPreserveEmpty(models []render.Model) []render.Model {
	if models == nil {
		return nil
	}
	out := make([]render.Model, len(models))
	copy(out, models)
	return out
}

func normalizeMagpieKey(raw string) (string, error) {
	value := strings.TrimSpace(strings.TrimRight(raw, "\r\n"))
	if value == "" {
		return "", errors.New("请填写 Magpie 密钥。")
	}
	if len(value) > 8192 {
		return "", errors.New("Magpie 密钥过长。")
	}
	if strings.ContainsAny(value, "\r\n\x00") {
		return "", errors.New("Magpie 密钥含非法字符。")
	}
	return value, nil
}

func validateMagpieSaveTarget(cfg Config, raw string) (CredentialTarget, error) {
	target, _, err := ParseMagpieTarget(raw)
	if err != nil {
		return CredentialTarget{}, err
	}
	if err := validateCredentialTargetForMode(cfg, ConnectionModeTakeover, target); err != nil {
		return CredentialTarget{}, &MagpieTargetError{Message: err.Error()}
	}
	return target, nil
}

func magpieInheritedTarget(cfg Config) (CredentialTarget, string, bool) {
	raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
	if raw == "" {
		return CredentialTarget{}, "", false
	}
	target, _, err := ParseMagpieTarget(raw)
	if err != nil {
		return CredentialTarget{}, raw, false
	}
	return target, DisplayMagpieTarget(target), true
}

func (c *RuntimeController) magpiePreviewSave(rawTarget string, snapshot *State) MagpieSavePreview {
	preview := MagpieSavePreview{}
	target, err := validateMagpieSaveTarget(c.cfg, rawTarget)
	if err != nil {
		preview.Error = err.Error()
		var targetErr *MagpieTargetError
		if errors.As(err, &targetErr) {
			preview.Suggestion = targetErr.Suggestion
		}
		return preview
	}
	preview.TargetValid = true
	preview.NormalizedAfter = DisplayMagpieTarget(target)
	preview.NormalizedBefore = preview.NormalizedAfter
	preview.RequiresKey = true
	if snapshot != nil {
		mode := magpieModeOf(*snapshot)
		if saved := snapshot.Connections.Magpie.Saved; saved != nil {
			preview.NormalizedBefore = DisplayMagpieTarget(saved.Target)
		} else if mode == ConnectionModeInherited {
			if _, display, ok := magpieInheritedTarget(c.cfg); ok {
				preview.NormalizedBefore = display
			} else if raw := strings.TrimSpace(c.cfg.Env("MAGPIE_BASE_URL")); raw != "" {
				preview.NormalizedBefore = raw
			}
		}
		preview.AddressChanged = preview.NormalizedBefore != "" && preview.NormalizedBefore != preview.NormalizedAfter
		haveSavedCredential := false
		if saved := snapshot.Connections.Magpie.Saved; saved != nil && saved.CredentialField != "" && saved.CredentialVersion > 0 {
			haveSavedCredential = true
		}
		preview.RequiresKey = preview.AddressChanged || !haveSavedCredential
	}
	return preview
}

func magpieVersion(state *State) int64 {
	maxVersion := state.CredentialVersionCounter
	if storedMax := maxStoredCredentialVersion(state); storedMax > maxVersion {
		maxVersion = storedMax
	}
	return maxVersion + 1
}

func (c *RuntimeController) saveMagpieConnectionLocked(input MagpieSaveInput) error {
	if err := c.writeBlockedError(); err != nil {
		return err
	}
	target, err := validateMagpieSaveTarget(c.cfg, input.Target)
	if err != nil {
		return err
	}
	keyInput := strings.TrimSpace(strings.TrimRight(input.APIKey, "\r\n"))
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	preview := c.magpiePreviewSave(input.Target, &snapshot)
	if preview.Error != "" {
		return errors.New(preview.Error)
	}
	if preview.AddressChanged && keyInput == "" {
		return errors.New("地址已变化，请重新输入密钥；旧密钥不会发送到新目标。")
	}
	if keyInput == "" && !preview.RequiresKey {
		// reuse saved credential
	} else if keyInput == "" {
		return errors.New("请填写 Magpie 密钥。")
	}
	var newKey []byte
	if keyInput != "" {
		normalized, normErr := normalizeMagpieKey(keyInput)
		if normErr != nil {
			return normErr
		}
		newKey = []byte(normalized)
	}
	if err := c.verifyPendingWriteStateLocked(snapshot, ServiceMagpie, ConnectionModeTakeover); err != nil {
		return err
	}
	saved := snapshot.Connections.Magpie.Saved
	mode := magpieModeOf(snapshot)
	clearResults := mode != ConnectionModeTakeover || saved == nil || saved.Target != target || keyInput != ""
	now := c.cfg.Now().UTC().Format(time.RFC3339Nano)
	var savedRecord *ConnectionRecord
	if newKey != nil {
		version := magpieVersion(&snapshot)
		if err := c.store.PutCredential(ServiceMagpie, magpieKeyField, target, version, newKey); err != nil {
			return err
		}
		savedRecord = &ConnectionRecord{
			Target: target, CredentialField: magpieKeyField,
			CredentialVersion: version, RecordedAt: now,
		}
		snapshot, err = c.store.Snapshot()
		if err != nil {
			return err
		}
	} else {
		if saved == nil {
			return errors.New("请填写 Magpie 密钥。")
		}
		savedRecord = copyConnectionRecord(saved)
		savedRecord.RecordedAt = now
		savedRecord.Profile = ""
		savedRecord.DefaultModel = ""
	}
	targetConn := ServiceConnectionState{
		Mode:      ConnectionModeTakeover,
		Saved:     savedRecord,
		Effective: copyConnectionRecord(savedRecord),
	}
	baseline := snapshot.Revision
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMagpie,
		BaselineRevision: baseline, TargetRevision: baseline + 1,
		Mode: ConnectionModeTakeover, Snapshot: targetConn,
	}
	if err := c.commitPendingLocked(pending); err != nil {
		return err
	}
	if clearResults {
		c.magpieClearResults()
	}
	c.setMagpieStartupRender(nil)
	return nil
}

func (c *RuntimeController) clearMagpieLocked() error {
	if err := c.writeBlockedError(); err != nil {
		return err
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	if err := c.verifyPendingWriteStateLocked(snapshot, ServiceMagpie, ConnectionModeDisabled); err != nil {
		return err
	}
	baseline := snapshot.Revision
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMagpie,
		BaselineRevision: baseline, TargetRevision: baseline + 1,
		Mode:              ConnectionModeDisabled,
		Snapshot:          ServiceConnectionState{Mode: ConnectionModeDisabled},
		DeleteCredentials: true,
	}
	if err := c.commitPendingLocked(pending); err != nil {
		return err
	}
	c.magpieClearResults()
	c.setMagpieStartupRender(nil)
	return nil
}

func (c *RuntimeController) restoreMagpieLocked() error {
	if err := c.writeBlockedError(); err != nil {
		return err
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		return err
	}
	if err := c.verifyPendingWriteStateLocked(snapshot, ServiceMagpie, ConnectionModeInherited); err != nil {
		return err
	}
	baseline := snapshot.Revision
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMagpie,
		BaselineRevision: baseline, TargetRevision: baseline + 1,
		Mode:              ConnectionModeInherited,
		Snapshot:          ServiceConnectionState{Mode: ConnectionModeInherited},
		DeleteCredentials: true,
	}
	if err := c.commitPendingLocked(pending); err != nil {
		return err
	}
	c.magpieClearResults()
	c.setMagpieStartupRender(nil)
	return nil
}

// magpieResolveBinding derives the current request binding from state. It
// never returns a failure for an unconfigured/disabled mode without a target;
// callers decide whether that is a page empty state or a query failure.
func (c *RuntimeController) magpieResolveBinding(snapshot State) (magpieResolvedBinding, *FailureInfo) {
	cfg := c.cfg.withDefaults()
	mode := magpieModeOf(snapshot)
	resolved := magpieResolvedBinding{Binding: magpieCacheBinding{Mode: mode}, Mode: mode}
	switch mode {
	case ConnectionModeDisabled:
		f := magpieFailure("已停用", "Magpie 已停用。", "请恢复继承配置或保存 Magpie 连接后重试。")
		return resolved, &f
	case ConnectionModeTakeover:
		saved := snapshot.Connections.Magpie.Saved
		if saved == nil || saved.CredentialField == "" || saved.CredentialVersion <= 0 {
			f := magpieFailure("需人工恢复", "已接管 Magpie，但保存的连接记录不完整。", "请修复状态快照，或在恢复备份后重启服务。")
			return resolved, &f
		}
		key, err := c.store.GetCredential(saved.CredentialField, ServiceMagpie, saved.Target, saved.CredentialVersion)
		if err != nil {
			f := magpieFailure("密钥不可用", "已保存的 Magpie 密钥不可用。", "请重新保存 Magpie 连接并填写密钥。")
			return resolved, &f
		}
		resolved.Target = saved.Target
		resolved.Key = string(key)
		resolved.Binding.Target = DisplayMagpieTarget(saved.Target)
		resolved.Binding.CredentialVersion = saved.CredentialVersion
		resolved.Binding.KeyHash = magpieKeyHash(resolved.Key)
		return resolved, nil
	case ConnectionModeInherited:
		raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
		if raw == "" {
			f := magpieFailure("未配置", "尚未配置 Magpie 服务根地址。", "请在页面保存连接，或在容器环境变量中设置 MAGPIE_BASE_URL。")
			return resolved, &f
		}
		target, _, err := ParseMagpieTarget(raw)
		if err != nil {
			f := magpieFailure("配置无效", "MAGPIE_BASE_URL 不是有效的 HTTP 或 HTTPS 服务根地址。", "请部署者修正环境变量，或在页面保存连接接管配置。")
			return resolved, &f
		}
		key := strings.TrimSpace(cfg.Env("MAGPIE_API_KEY"))
		if key == "" {
			f := magpieFailure("未配置密钥", "环境变量中没有 Magpie 密钥。", "请在页面保存连接并填写密钥，或在容器环境变量中设置 MAGPIE_API_KEY。")
			return resolved, &f
		}
		resolved.Target = target
		resolved.Key = key
		resolved.Binding.Target = DisplayMagpieTarget(target)
		resolved.Binding.KeyHash = magpieKeyHash(key)
		return resolved, nil
	default:
		f := magpieFailure("需人工恢复", "Magpie 模式无效。", "请修复状态快照后重启服务。")
		return resolved, &f
	}
}

func (c *RuntimeController) magpieOperationBlocked() *FailureInfo {
	if c.lockErr != nil {
		if errors.Is(c.lockErr, ErrRuntimeLockBusy) {
			f := magpieFailure("运行锁占用", "另一个入口持有运行锁，当前不能发起 Magpie 查询或刷新。", "请等待另一个入口结束后重启服务。")
			return &f
		}
		f := magpieFailure("需人工恢复", "运行锁不可用，当前不能发起 Magpie 查询或刷新。", "请检查运行目录与权限后重启服务。")
		return &f
	}
	if err := c.recoveryErr(); err != nil {
		f := magpieFailure("需人工恢复", "运行状态需要人工恢复，当前不能发起 Magpie 查询或刷新。", "请按 Magpie 页面提示修复后重启服务。")
		return &f
	}
	if c.stateErr != nil {
		f := magpieFailure("状态存储只读", "状态存储只读，当前不能发起 Magpie 查询或刷新。", "请从备份恢复状态后重启服务。")
		return &f
	}
	paths := RuntimeContractForHome(c.cfg.Home)
	marker, markerExists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil {
		f := magpieFailure("需人工恢复", "运行标记损坏，当前不能发起 Magpie 查询或刷新。", "请按 Magpie 页面提示修复后重启服务。")
		return &f
	}
	markerMode, err := RuntimeServiceMode(marker, markerExists, ServiceMagpie)
	if err != nil {
		f := magpieFailure("需人工恢复", "运行标记损坏，当前不能发起 Magpie 查询或刷新。", "请按 Magpie 页面提示修复后重启服务。")
		return &f
	}
	if _, exists, pendingErr := LoadRuntimeModePending(paths.Pending); pendingErr != nil || exists {
		f := magpieFailure("需人工恢复", "模式切换尚未完成，当前不能发起 Magpie 查询或刷新。", "请刷新页面；若仍存在，请重启管理服务完成恢复。")
		return &f
	}
	snapshot, snapErr := c.store.Snapshot()
	if snapErr != nil {
		f := magpieFailure("状态存储只读", "状态存储只读，当前不能发起 Magpie 查询或刷新。", "请从备份恢复状态后重启服务。")
		return &f
	}
	if markerMode != magpieModeOf(snapshot) {
		f := magpieFailure("需人工恢复", "运行标记与状态不一致，当前不能发起 Magpie 查询或刷新。", "请按 Magpie 页面提示修复后重启服务。")
		return &f
	}
	return nil
}

func (c *RuntimeController) magpieQuery() (*MagpieQueryView, *FailureInfo) {
	cfg := c.cfg.withDefaults()
	if blocked := c.magpieOperationBlocked(); blocked != nil {
		return nil, blocked
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		f := magpieFailure("状态存储只读", "无法读取 Magpie 状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	resolved, failure := c.magpieResolveBinding(snapshot)
	if failure != nil {
		return nil, failure
	}
	raw, requestFailure := fetchMagpieJSON(cfg, resolved.Mode, resolved.Target, resolved.Key, magpieMeEndpoint)
	var view *MagpieQueryView
	if requestFailure == nil {
		view, requestFailure = parseMagpieQueryResponse(raw, cfg.Now())
	}
	current, currentErr := c.store.Snapshot()
	if currentErr != nil {
		f := magpieFailure("状态存储只读", "无法核对 Magpie 连接状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	currentResolved, _ := c.magpieResolveBinding(current)
	if currentResolved.Binding != resolved.Binding {
		f := magpieFailure("连接已变化", "连接或密钥在查询期间发生变化，本次结果未采用。", "请基于当前连接重新查询。")
		return nil, &f
	}
	if requestFailure != nil {
		c.magpieSetQueryResult(resolved.Binding, nil, requestFailure)
		return nil, requestFailure
	}
	c.magpieSetQueryResult(resolved.Binding, view, nil)
	return view, nil
}

func (c *RuntimeController) magpieRefreshModels() (*MagpieModelsView, *FailureInfo) {
	cfg := c.cfg.withDefaults()
	if blocked := c.magpieOperationBlocked(); blocked != nil {
		return nil, blocked
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		f := magpieFailure("状态存储只读", "无法读取 Magpie 状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	resolved, failure := c.magpieResolveBinding(snapshot)
	if failure != nil {
		return nil, failure
	}
	body, requestFailure := fetchMagpieRaw(cfg, resolved.Mode, resolved.Target, resolved.Key, magpieModelsEndpoint)
	var view *MagpieModelsView
	var syncModels []render.Model
	if requestFailure == nil {
		raw, decodeFailure := decodeMagpieJSONObject(body)
		if decodeFailure != nil {
			requestFailure = decodeFailure
		} else {
			view, requestFailure = parseMagpieModelsResponse(raw, cfg.Now())
			if parsed, parseErr := render.ParseModelsResponse(body); parseErr == nil {
				if requestFailure == nil {
					syncModels = parsed
				} else if magpieModelsResponseHasMissingID(raw) {
					// The display parser requires id; the startup parser also
					// accepts model/slug/name and skips entries without any id.
					syncModels = parsed
					view = magpieModelsViewFromRender(parsed, cfg.Now())
					requestFailure = nil
				}
			} else if requestFailure == nil {
				// The display parser accepted a shape the sync renderer cannot
				// parse. Treat it as an invalid response so a malformed body can
				// never be mistaken for a legal empty list that clears models.
				failure := magpieFailure("模型响应无法解析", "模型列表响应无法解析，无法生成同步预览。", "请稍后重试；如持续出现请检查网关 /v1/models 响应。")
				requestFailure = &failure
			}
		}
	}
	current, currentErr := c.store.Snapshot()
	if currentErr != nil {
		f := magpieFailure("状态存储只读", "无法核对 Magpie 连接状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	currentResolved, _ := c.magpieResolveBinding(current)
	if currentResolved.Binding != resolved.Binding {
		f := magpieFailure("连接已变化", "连接或密钥在刷新期间发生变化，本次结果未采用。", "请基于当前连接重新刷新模型目录。")
		return nil, &f
	}
	if requestFailure != nil {
		c.magpieSetModelsResultWithRender(resolved.Binding, nil, nil, requestFailure)
		return nil, requestFailure
	}
	c.magpieSetModelsResultWithRender(resolved.Binding, view, syncModels, nil)
	return view, nil
}

func magpieMCPRequest(cfg Config, mode string, target CredentialTarget, key, endpoint, scope string) (map[string]any, *FailureInfo) {
	body, status, failure := fetchMagpieRawStatus(cfg, mode, target, key, endpoint)
	if failure != nil {
		if status != 0 {
			mapped := magpieMCPStatusFailure(status, scope)
			return nil, &mapped
		}
		mapped := magpieMCPMappedFailure(failure)
		return nil, &mapped
	}
	raw, decodeFailure := decodeMagpieJSONObject(body)
	if decodeFailure != nil {
		invalid := magpieMCPInvalidFailure()
		return nil, &invalid
	}
	return raw, nil
}

func (c *RuntimeController) magpieMCPDirectory() (*MagpieMCPDirectoryView, *FailureInfo) {
	cfg := c.cfg.withDefaults()
	if blocked := c.magpieOperationBlocked(); blocked != nil {
		return nil, blocked
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		f := magpieFailure("状态存储只读", "无法读取 Magpie 状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	resolved, failure := c.magpieResolveBinding(snapshot)
	if failure != nil {
		return nil, failure
	}
	raw, requestFailure := magpieMCPRequest(cfg, resolved.Mode, resolved.Target, resolved.Key, magpieMCPEndpoint, magpieMCPDirectoryScope)
	var view *MagpieMCPDirectoryView
	if requestFailure == nil {
		view, requestFailure = parseMagpieMCPDirectoryResponse(raw, cfg.Now())
	}
	current, currentErr := c.store.Snapshot()
	if currentErr != nil {
		f := magpieFailure("状态存储只读", "无法核对 Magpie 连接状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	currentResolved, _ := c.magpieResolveBinding(current)
	if currentResolved.Binding != resolved.Binding {
		f := magpieFailure("连接已变化", "连接或密钥在查询期间发生变化，本次结果未采用。", "请基于当前连接重新查询。")
		return nil, &f
	}
	if requestFailure != nil {
		c.magpieSetMCPDirectoryResult(resolved.Binding, nil, requestFailure)
		return nil, requestFailure
	}
	c.magpieSetMCPDirectoryResult(resolved.Binding, view, nil)
	return view, nil
}

func (c *RuntimeController) magpieMCPHub() (*MagpieMCPHubView, *FailureInfo) {
	cfg := c.cfg.withDefaults()
	if blocked := c.magpieOperationBlocked(); blocked != nil {
		return nil, blocked
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		f := magpieFailure("状态存储只读", "无法读取 Magpie 状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	resolved, failure := c.magpieResolveBinding(snapshot)
	if failure != nil {
		return nil, failure
	}
	raw, requestFailure := magpieMCPRequest(cfg, resolved.Mode, resolved.Target, resolved.Key, magpieV1Endpoint, magpieMCPHubScope)
	var view *MagpieMCPHubView
	if requestFailure == nil {
		view, requestFailure = parseMagpieMCPHubResponse(raw)
	}
	current, currentErr := c.store.Snapshot()
	if currentErr != nil {
		f := magpieFailure("状态存储只读", "无法核对 Magpie 连接状态。", "请从备份恢复状态后重启服务。")
		return nil, &f
	}
	currentResolved, _ := c.magpieResolveBinding(current)
	if currentResolved.Binding != resolved.Binding {
		f := magpieFailure("连接已变化", "连接或密钥在查询期间发生变化，本次结果未采用。", "请基于当前连接重新查询。")
		return nil, &f
	}
	if requestFailure != nil {
		c.magpieSetMCPHubResult(resolved.Binding, nil, requestFailure)
		return nil, requestFailure
	}
	c.magpieSetMCPHubResult(resolved.Binding, view, nil)
	return view, nil
}

func magpieModelsResponseHasMissingID(raw map[string]any) bool {
	data, ok := raw["data"]
	if !ok {
		return false
	}
	array, ok := magpieArray(data)
	if !ok {
		return false
	}
	for _, item := range array {
		object, ok := magpieObject(item)
		if !ok {
			continue
		}
		id, ok := object["id"].(string)
		if !ok || strings.TrimSpace(id) == "" {
			return true
		}
	}
	return false
}

func magpieModelsViewFromRender(models []render.Model, now time.Time) *MagpieModelsView {
	view := &MagpieModelsView{At: formatMagpieShortTime(now), Status: "刷新成功"}
	formatted := formatSyncTime(view.At, now)
	view.AtText, view.AtTitle, view.AtDatetime = formatted.Display, formatted.Title, formatted.Datetime
	for _, model := range models {
		label := "未知"
		if model.DisplayName != nil && strings.TrimSpace(*model.DisplayName) != "" {
			label = *model.DisplayName
		}
		entry := MagpieModelEntry{ID: model.ID, Label: label, Context: "未知", MaxOutput: "未知", Modalities: "未知"}
		if model.ContextWindow != nil && *model.ContextWindow > 0 {
			entry.Context = magpieFormatK(strconv.Itoa(*model.ContextWindow))
		}
		if model.MaxTokens != nil && *model.MaxTokens > 0 {
			entry.MaxOutput = magpieFormatK(strconv.Itoa(*model.MaxTokens))
		}
		if len(model.Input) > 0 {
			parts := make([]string, 0, len(model.Input))
			for _, input := range model.Input {
				parts = append(parts, magpieDisplayModality(input))
			}
			entry.Modalities = strings.Join(parts, "、")
		}
		view.Models = append(view.Models, entry)
	}
	return view
}

func (c *RuntimeController) magpiePageView() MagpiePageView {
	cfg := c.cfg.withDefaults()
	view := MagpiePageView{
		NativeMode:        cfg.NativeMode,
		AllowedTargets:    append([]string(nil), cfg.AllowedTargets...),
		AllowedTargetsSet: len(cfg.AllowedTargets) > 0,
		KeySource:         "未配置",
	}
	view.Status.Mode = ConnectionModeInherited
	paths := RuntimeContractForHome(cfg.Home)
	markerFailed := ""
	markerMode := ConnectionModeInherited
	if marker, exists, err := LoadTakeoverMarker(paths.Marker); err != nil {
		markerFailed = "运行标记损坏"
	} else if mode, modeErr := RuntimeServiceMode(marker, exists, ServiceMagpie); modeErr != nil {
		markerFailed = "运行标记损坏"
	} else {
		markerMode = mode
	}
	lockBusy := false
	if c.lockErr != nil {
		if errors.Is(c.lockErr, ErrRuntimeLockBusy) {
			lockBusy = true
			view.Status.LockHeld = true
			view.Status.LockMessage = "另一个入口持有运行锁；当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。"
			view.Status.Blocked = true
			view.Status.BlockedReason = "另一个入口持有运行锁"
		} else {
			markerFailed = "运行锁不可用"
		}
	}
	if !lockBusy {
		if pending, exists, err := LoadRuntimeModePending(paths.Pending); err != nil || exists {
			_ = pending
			markerFailed = "模式切换尚未完成"
		}
	}
	if recovery := c.recoveryErr(); recovery != nil {
		message := runtimeBlockedMessage(recovery, nil)
		if message == "" {
			message = "运行状态需要人工恢复"
		}
		markerFailed = message
	}
	var snapshot State
	var snapErr error
	if c.stateErr != nil {
		snapErr = c.stateErr
	} else {
		snapshot, snapErr = c.store.Snapshot()
	}
	stateMissingUnderLock := false
	if snapErr != nil && lockBusy && c.stateErr == nil && errors.Is(snapErr, ErrStateUnavailable) {
		// Another entry holds the runtime lock and has not created the state
		// snapshot yet. Stay read-only instead of treating that as recovery.
		snapshot = State{}
		snapErr = nil
		stateMissingUnderLock = true
	}
	if snapErr != nil {
		view.StateError = "状态存储只读"
		markerFailed = "状态存储只读"
	}
	if markerFailed != "" || (!lockBusy && !stateMissingUnderLock && snapErr == nil && markerMode != magpieModeOf(snapshot)) {
		if markerFailed == "" {
			markerFailed = "运行标记与状态不一致"
		}
		view.Status.State = MagpieStateRecovery
		view.Status.Label = "需人工恢复"
		view.Status.ManualRecovery = true
		view.Status.Blocked = true
		view.Status.BlockedReason = markerFailed
		view.Status.Reason = markerFailed
		mode := ConnectionModeInherited
		if snapErr == nil {
			mode = magpieModeOf(snapshot)
		}
		view.Status.Mode = mode
		view.Status.RecoveryAction = "请核对并修复 takeover.json 与 state.json 的 Magpie 模式，或恢复备份后重启服务。"
		view.Status.NextStep = view.Status.RecoveryAction
		view.Mode = mode
		if mode == ConnectionModeTakeover {
			view.NoSyncScopeText = MagpieTakeoverNoScopeText
			if snapErr == nil && syncScopeConfirmed(snapshot) {
				view.NoSyncScopeText = ""
			}
		}
		c.attachStartupFailure(&view)
		return view
	}
	mode := magpieModeOf(snapshot)
	view.Mode = mode
	view.Status.Mode = mode
	if mode == ConnectionModeTakeover && snapshot.Connections.Magpie.Saved == nil {
		view.Status.State = MagpieStateRecovery
		view.Status.Label = "需人工恢复"
		view.Status.ManualRecovery = true
		view.Status.Blocked = true
		view.Status.BlockedReason = "保存的连接记录缺失"
		view.Status.Reason = view.Status.BlockedReason
		view.Status.RecoveryAction = "请修复状态快照，或在恢复备份后重启服务。"
		view.Status.NextStep = view.Status.RecoveryAction
		if snapshot.Connections.Magpie.Saved == nil && syncScopeConfirmed(snapshot) && view.NoSyncScopeText != "" {
			view.NoSyncScopeText = ""
		}
		c.attachStartupFailure(&view)
		return view
	}
	switch mode {
	case ConnectionModeDisabled:
		view.Status.State = MagpieStateDisabled
		view.Status.Label = "已停用"
		view.Status.NextStep = "如需恢复，请使用「恢复继承配置」。"
	case ConnectionModeTakeover:
		saved := snapshot.Connections.Magpie.Saved
		view.Status.State = MagpieStateTakeover
		view.Status.Label = "已接管"
		view.NoSyncScopeText = MagpieTakeoverNoScopeText
		view.Saved = MagpieSavedView{
			Configured: true, Target: DisplayMagpieTarget(saved.Target),
			Credential: "已配置", CredentialVersion: saved.CredentialVersion,
		}
		view.Target = DisplayMagpieTarget(saved.Target)
		view.TargetInput = view.Target
		view.KeyConfigured = saved.CredentialField != "" && saved.CredentialVersion > 0
		view.KeySource = webManagedSourceLabel(c.cfg.NativeMode)
		if view.KeyConfigured {
			view.Status.Reason = "密钥：已配置"
		} else {
			view.Status.Reason = "密钥：未配置"
		}
		view.Effective = MagpieEffectiveView{
			Active: view.KeyConfigured, Source: webManagedSourceLabel(c.cfg.NativeMode),
			Target: view.Target, KeyConfigured: view.KeyConfigured,
		}
		view.AutoRefresh = view.KeyConfigured
	case ConnectionModeInherited:
		raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
		keyConfigured := strings.TrimSpace(cfg.Env("MAGPIE_API_KEY")) != ""
		view.KeyConfigured = keyConfigured
		if keyConfigured {
			view.KeySource = "环境变量"
		}
		if raw == "" {
			view.Status.State = MagpieStateUnconfigured
			view.Status.Label = "未配置 Magpie"
			view.Status.NextStep = "请配置页面连接，或设置 MAGPIE_BASE_URL 环境变量。"
		} else {
			view.Status.State = MagpieStateInherited
			view.Status.Label = "使用环境配置"
			view.ClaudeStartupSkipped = true
			view.ClaudeStartupText = MagpieClaudeStartupSkipText
			view.ClaudeStartupPrefix = MagpieClaudeStartupSkipPrefix
			view.ClaudeStartupSuffix = MagpieClaudeStartupSkipSuffix
			view.ClaudeStartupLink = true
			target, display, ok := magpieInheritedTarget(cfg)
			addressValid := false
			if ok {
				view.Target = display
				view.TargetInput = display
				view.Effective = MagpieEffectiveView{Active: keyConfigured, Source: "环境变量", Target: display, KeyConfigured: keyConfigured}
				if policyErr := validateCredentialTargetForMode(cfg, ConnectionModeInherited, target); policyErr != nil {
					view.Status.Reason = "MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置不受影响。"
					view.Status.NextStep = "需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理访问的地址。"
				} else {
					addressValid = true
				}
			} else {
				view.Target = raw
				view.TargetInput = raw
				view.Status.Reason = "MAGPIE_BASE_URL 不是有效的 HTTP 或 HTTPS 服务根地址。"
				view.Status.NextStep = "请部署者修正环境变量，或在页面保存连接接管配置。"
			}
			if !addressValid {
				view.ClaudeStartupText = MagpieClaudeStartupAddressInvalidText
				view.ClaudeStartupPrefix = ""
				view.ClaudeStartupSuffix = ""
				view.ClaudeStartupLink = false
			}
			view.StartupRender = c.magpieStartupRenderForPage(mode, raw)
			view.AutoRefresh = keyConfigured && addressValid
		}
	}
	if mode == ConnectionModeInherited || mode == ConnectionModeTakeover {
		resolved, bindingFailure := c.magpieResolveBinding(snapshot)
		if bindingFailure == nil {
			if query, fail := c.magpieCachedQuery(resolved.Binding); query != nil || fail != nil {
				view.Query = query
				view.QueryFailure = fail
			}
			if models, fail := c.magpieCachedModels(resolved.Binding); models != nil || fail != nil {
				view.Models = models
				view.ModelsFailure = fail
			}
			if directory, fail := c.magpieCachedMCPDirectory(resolved.Binding); directory != nil || fail != nil {
				view.MCPDirectory = directory
				view.MCPDirectoryFailure = fail
			}
			if hub, fail := c.magpieCachedMCPHub(resolved.Binding); hub != nil || fail != nil {
				view.MCPHub = hub
				view.MCPHubFailure = fail
			}
		}
	}
	if view.Query != nil && view.Query.ReadOnly {
		view.ReadOnlyTag = MagpieReadOnlyTag
		view.ReadOnlyNote = MagpieReadOnlyNote
	}
	if snapErr == nil && syncScopeConfirmed(snapshot) {
		view.NoSyncScopeText = ""
	}
	view.GoSync = c.magpieGoSync(snapshot, view, snapErr)
	return view
}

func (c *RuntimeController) magpieGoSyncAddressValid(snapshot State, mode string) bool {
	cfg := c.cfg.withDefaults()
	var target CredentialTarget
	switch mode {
	case ConnectionModeInherited:
		inherited, _, ok := magpieInheritedTarget(cfg)
		if !ok {
			return false
		}
		target = inherited
	case ConnectionModeTakeover:
		saved := snapshot.Connections.Magpie.Saved
		if saved == nil {
			return false
		}
		target = saved.Target
	default:
		return false
	}
	return validateCredentialTargetLocally(cfg, mode, target) == nil
}

func (c *RuntimeController) magpieGoSync(snapshot State, view MagpiePageView, snapErr error) bool {
	if snapErr != nil || c.magpieOperationBlocked() != nil {
		return false
	}
	if view.Status.Blocked || view.Status.LockHeld || view.Status.ManualRecovery {
		return false
	}
	if view.Status.State != MagpieStateTakeover && view.Status.State != MagpieStateInherited {
		return false
	}
	if !c.magpieGoSyncAddressValid(snapshot, magpieModeOf(snapshot)) {
		return false
	}
	if !view.KeyConfigured {
		return false
	}
	if view.Query != nil && view.Query.ReadOnly {
		return false
	}
	if syncScopeConfirmed(snapshot) {
		return false
	}
	return true
}
