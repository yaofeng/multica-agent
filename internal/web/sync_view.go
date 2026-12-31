package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	syncConfirmAction = "sync_apply"
	syncChangedText   = "来源或文件有变化，已重新预览，请核对。"
	syncPendingLabel  = "结果待核实"

	syncCodeConfirmExpired    = "confirm_expired"
	syncCodeConfirmInvalid    = "confirm_invalid"
	syncCodeSyncChanged       = "sync_changed"
	syncCodeOperationConflict = "operation_conflict"

	syncEntryKindForm           = "form"
	syncEntryKindNoKey          = "no_key"
	syncEntryKindReadOnly       = "readonly"
	syncEntryKindDisabled       = "disabled"
	syncEntryKindPageReadOnly   = "page_readonly"
	syncEntryKindAddressInvalid = "address_invalid"

	SyncResultPending       = "pending"
	SyncResultWritten       = "written"
	SyncResultUnchanged     = "unchanged"
	SyncResultSkipped       = "skipped"
	SyncResultBlocked       = "blocked"
	SyncResultUnwritten     = "unwritten"
	SyncResultRecovered     = "recovered"
	SyncResultRestoreFailed = "restore_failed"

	SyncStatusWritten   = "written"
	SyncStatusPartial   = "partial"
	SyncStatusUnwritten = "unwritten"
	SyncStatusUnchanged = "unchanged"
)

type SyncEntryView struct {
	Ready         bool         `json:"ready"`
	Blocked       bool         `json:"blocked"`
	Kind          string       `json:"kind,omitempty"`
	Failure       *FailureInfo `json:"failure,omitempty"`
	KeyConfigured bool         `json:"key_configured"`
	KeyReadOnly   bool         `json:"key_read_only"`
	QueryReady    bool         `json:"query_ready"`
	ModelsReady   bool         `json:"models_ready"`
	AddressValid  bool         `json:"address_valid"`
	GoSync        bool         `json:"go_sync"`
}

type SyncModelOption struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

type SyncSourceView struct {
	Mode             string             `json:"mode"`
	ModeLabel        string             `json:"mode_label"`
	Target           string             `json:"target,omitempty"`
	KeyConfigured    bool               `json:"key_configured"`
	KeySource        string             `json:"key_source,omitempty"`
	KeyReadOnly      bool               `json:"key_read_only"`
	AddressValid     bool               `json:"address_valid"`
	QueryReady       bool               `json:"query_ready"`
	QueryAt          string             `json:"query_at,omitempty"`
	QueryAtText      string             `json:"query_at_text,omitempty"`
	QueryAtTitle     string             `json:"query_at_title,omitempty"`
	QueryAtDatetime  string             `json:"query_at_datetime,omitempty"`
	ModelsReady      bool               `json:"models_ready"`
	ModelsAt         string             `json:"models_at,omitempty"`
	ModelsAtText     string             `json:"models_at_text,omitempty"`
	ModelsAtTitle    string             `json:"models_at_title,omitempty"`
	ModelsAtDatetime string             `json:"models_at_datetime,omitempty"`
	ModelsCount      int                `json:"models_count"`
	Reconcile        *SyncReconcileView `json:"reconcile,omitempty"`
	ClaudeMCP        *SyncClaudeMCPView `json:"claude_mcp,omitempty"`
}

type SyncToolKeyView struct {
	Tool      string `json:"tool"`
	ToolLabel string `json:"tool_label"`
	Status    string `json:"status"`
	Label     string `json:"label"`
	Available bool   `json:"available"`
	Detail    string `json:"detail,omitempty"`
	NextStep  string `json:"next_step,omitempty"`
}

func (v SyncToolKeyView) BadgeClass() string {
	switch v.Status {
	case ToolKeyStatusAvailable:
		return "ok"
	case ToolKeyStatusVerificationRequired:
		return "warn"
	default:
		return "err"
	}
}

type SyncScopeView struct {
	Targets       []string               `json:"targets"`
	Contents      []string               `json:"contents"`
	ChangeDefault bool                   `json:"change_default_model"`
	DefaultModel  string                 `json:"default_model,omitempty"`
	MCPMode       string                 `json:"mcp_mode,omitempty"`
	MCPServices   []SyncMCPService       `json:"mcp_services,omitempty"`
	MCPLegacy     bool                   `json:"mcp_legacy,omitempty"`
	Connection    *SyncConnectionBinding `json:"connection,omitempty"`
	ConfirmedAt   string                 `json:"confirmed_at,omitempty"`
}

type SyncResultView struct {
	At                 string           `json:"at"`
	AtText             string           `json:"at_text,omitempty"`
	AtTitle            string           `json:"at_title,omitempty"`
	AtDatetime         string           `json:"at_datetime,omitempty"`
	Status             string           `json:"status"`
	Label              string           `json:"label,omitempty"`
	Detail             string           `json:"detail,omitempty"`
	CredentialVersion  int64            `json:"credential_version,omitempty"`
	Pending            bool             `json:"pending,omitempty"`
	Targets            []string         `json:"targets,omitempty"`
	Contents           []string         `json:"contents,omitempty"`
	Items              []SyncItemResult `json:"items,omitempty"`
	WrittenCount       int              `json:"written_count,omitempty"`
	RestoreFailed      bool             `json:"restore_failed,omitempty"`
	RestoreFailedFiles []string         `json:"restore_failed_files,omitempty"`
}

type SyncPageView struct {
	NativeMode           bool               `json:"-"`
	Entry                SyncEntryView      `json:"entry"`
	Source               SyncSourceView     `json:"source"`
	KeyAvailability      []SyncToolKeyView  `json:"key_availability,omitempty"`
	ConfirmedScope       *SyncScopeView     `json:"confirmed_scope,omitempty"`
	LastSync             *SyncResultView    `json:"last_sync,omitempty"`
	Operation            *Operation         `json:"operation,omitempty"`
	Pending              bool               `json:"pending"`
	PendingSync          bool               `json:"pending_sync"`
	PendingSyncText      string             `json:"pending_sync_text,omitempty"`
	ScopeConfirmed       bool               `json:"scope_confirmed"`
	Models               []SyncModelOption  `json:"models,omitempty"`
	DSHProfiles          []string           `json:"dsh_profiles,omitempty"`
	DSHProfilesAvailable bool               `json:"dsh_profiles_available"`
	Reconcile            *SyncReconcileView `json:"reconcile,omitempty"`
	ClaudeMCP            *SyncClaudeMCPView `json:"claude_mcp,omitempty"`
	MCPScope             *SyncMCPScopeView  `json:"mcp_scope,omitempty"`
	MCPScopeJSON         string             `json:"-"`
}

type SyncSelectionView struct {
	Targets            []string         `json:"targets"`
	Contents           []string         `json:"contents"`
	DefaultModel       string           `json:"default_model,omitempty"`
	ChangeDefault      bool             `json:"change_default_model,omitempty"`
	OverwriteUnmanaged bool             `json:"overwrite_unmanaged,omitempty"`
	MCPMode            string           `json:"mcp_mode,omitempty"`
	MCPServices        []SyncMCPService `json:"mcp_services,omitempty"`
	MCPCleanup         []string         `json:"mcp_cleanup,omitempty"`
	MCPLegacy          bool             `json:"mcp_legacy,omitempty"`
}

type SyncPreviewView struct {
	Selection       SyncSelectionView         `json:"selection"`
	Targets         []render.TargetPlan       `json:"targets"`
	Warnings        []string                  `json:"warnings,omitempty"`
	KeyStatus       string                    `json:"key_status,omitempty"`
	Source          SyncSourceView            `json:"source"`
	Changes         int                       `json:"changes"`
	TotalFiles      int                       `json:"total_files"`
	HasChanges      bool                      `json:"has_changes"`
	RecheckRequired bool                      `json:"recheck_required,omitempty"`
	Blocked         bool                      `json:"blocked"`
	Cleanup         []render.CleanupCandidate `json:"cleanup,omitempty"`
	ScopeChanged    bool                      `json:"scope_changed,omitempty"`
	ScopeOnly       bool                      `json:"scope_only,omitempty"`
	Confirmable     bool                      `json:"confirmable"`
}

type SyncPreviewResponse struct {
	Preview      *SyncPreviewView `json:"preview"`
	ConfirmToken string           `json:"confirm_token,omitempty"`
	Message      string           `json:"message,omitempty"`
	Unchanged    bool             `json:"unchanged,omitempty"`
}

type SyncOperationResult struct {
	Status     string           `json:"status"`
	Detail     string           `json:"detail,omitempty"`
	At         string           `json:"at,omitempty"`
	AtText     string           `json:"at_text,omitempty"`
	AtTitle    string           `json:"at_title,omitempty"`
	AtDatetime string           `json:"at_datetime,omitempty"`
	Targets    []SyncItemResult `json:"targets"`
}

type syncSelection struct {
	Targets            []string
	Contents           []string
	DefaultModel       string
	ChangeDefault      bool
	OverwriteUnmanaged bool
	MCPLegacy          bool
	MCPMode            string
	MCPServices        []SyncMCPService
	MCPCleanup         []string
}

type syncTokenPayload struct {
	Targets            []string              `json:"targets"`
	Contents           []string              `json:"contents"`
	DefaultModel       string                `json:"default_model,omitempty"`
	ChangeDefault      bool                  `json:"change_default_model,omitempty"`
	OverwriteUnmanaged bool                  `json:"overwrite_unmanaged,omitempty"`
	MCPMode            string                `json:"mcp_mode,omitempty"`
	MCPServices        []SyncMCPService      `json:"mcp_services,omitempty"`
	MCPCleanup         []string              `json:"mcp_cleanup,omitempty"`
	MCPLegacy          bool                  `json:"mcp_legacy,omitempty"`
	Connection         SyncConnectionBinding `json:"connection"`
	ModelSnapshot      string                `json:"model_snapshot,omitempty"`
	FileFingerprint    string                `json:"file_fingerprint"`
}

func SyncToolDisplayNameTemplate(tool string) string {
	return syncToolDisplayName(tool)
}

func syncToolDisplayName(tool string) string {
	switch tool {
	case "dsh":
		return "DSH"
	case "codex":
		return "Codex"
	case "claude":
		return "Claude Code"
	default:
		return tool
	}
}

func syncResultLabel(result string) string {
	switch result {
	case SyncResultPending:
		return syncPendingLabel
	case SyncResultWritten:
		return "已写入"
	case SyncResultUnchanged:
		return "已是最新"
	case SyncResultSkipped:
		return "已跳过"
	case SyncResultBlocked:
		return "暂不能写入"
	case SyncResultUnwritten:
		return "未写入"
	case SyncResultRecovered:
		return "已恢复原文件"
	case SyncResultRestoreFailed:
		return "恢复失败"
	default:
		return result
	}
}

func syncOverallLabel(status string) string {
	switch status {
	case SyncResultPending:
		return syncPendingLabel
	case SyncStatusWritten:
		return "已写入"
	case SyncStatusPartial:
		return "部分完成"
	case SyncStatusUnwritten:
		return "未写入"
	case SyncStatusUnchanged:
		return "已是最新"
	default:
		return status
	}
}

func syncItemsFromApplyResult(result render.ApplyResult, key string) []SyncItemResult {
	items := make([]SyncItemResult, 0, len(result.Targets))
	for _, target := range result.Targets {
		item := SyncItemResult{
			Tool:               target.Tool,
			Result:             target.Status,
			Class:              string(target.Class),
			Reason:             sanitizeSyncText(target.Reason, key),
			Files:              append([]string(nil), target.Files...),
			Restored:           target.Status == SyncResultRecovered,
			RestoreFailedFiles: append([]string(nil), target.RestoreFailedFiles...),
			KeyStatus:          target.KeyStatus,
		}
		fillSyncItemPresentation(&item)
		items = append(items, item)
	}
	return items
}

func syncPendingItems(targets []string) []SyncItemResult {
	items := make([]SyncItemResult, 0, len(targets))
	for _, tool := range targets {
		item := SyncItemResult{Tool: tool, Result: SyncResultPending}
		fillSyncItemPresentation(&item)
		items = append(items, item)
	}
	return items
}

func syncRollupStatus(items []SyncItemResult) string {
	if len(items) == 0 {
		return SyncStatusUnchanged
	}
	successes := 0
	written := 0
	failures := 0
	restoreFailed := false
	for _, item := range items {
		switch item.Result {
		case SyncResultWritten, SyncResultUnchanged:
			successes++
			if item.Result == SyncResultWritten {
				written++
			}
		case SyncResultRestoreFailed:
			restoreFailed = true
			failures++
		default:
			failures++
		}
	}
	switch {
	case restoreFailed:
		return SyncStatusPartial
	case failures == 0 && written > 0:
		return SyncStatusWritten
	case failures == 0:
		return SyncStatusUnchanged
	case successes > 0:
		return SyncStatusPartial
	default:
		return SyncStatusUnwritten
	}
}

func syncDetailFromItems(items []SyncItemResult) string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		label := syncResultLabel(item.Result)
		if label == "" || label == item.Result {
			continue
		}
		parts = append(parts, syncToolDisplayName(item.Tool)+" "+label)
	}
	return strings.Join(parts, "；")
}

func syncPendingSummary(at string, selection syncSelection, binding SyncConnectionBinding) *ResultSummary {
	items := syncPendingItems(selection.Targets)
	return &ResultSummary{
		At:                at,
		Status:            SyncResultPending,
		Pending:           true,
		Targets:           append([]string(nil), selection.Targets...),
		Contents:          append([]string(nil), selection.Contents...),
		CredentialVersion: binding.CredentialVersion,
		Items:             items,
	}
}

func syncFinalSummary(items []SyncItemResult, at string, selection syncSelection, binding SyncConnectionBinding) *ResultSummary {
	status := syncRollupStatus(items)
	return &ResultSummary{
		At:                at,
		Status:            status,
		Detail:            syncDetailFromItems(items),
		Targets:           append([]string(nil), selection.Targets...),
		Contents:          append([]string(nil), selection.Contents...),
		CredentialVersion: binding.CredentialVersion,
		Items:             items,
	}
}

func syncScopeConfirmedState(sync SyncState) bool {
	return sync.Connection != nil && sync.ConfirmedAt != ""
}

func syncScopeConfirmed(snapshot State) bool {
	return syncScopeConfirmedState(snapshot.Sync)
}

func syncScopeFromState(sync SyncState) *SyncScopeView {
	if !syncScopeConfirmedState(sync) {
		return nil
	}
	view := &SyncScopeView{
		Targets:       append([]string(nil), sync.Targets...),
		Contents:      append([]string(nil), sync.Contents...),
		ChangeDefault: sync.ChangeDefault,
		DefaultModel:  sync.DefaultModel,
		ConfirmedAt:   sync.ConfirmedAt,
	}
	if syncSelectionHas(sync.Contents, "mcp") {
		if sync.MCPMode == "" {
			view.MCPMode = syncMCPModeCustom
			view.MCPServices = legacySyncMCPServices()
			view.MCPLegacy = true
		} else {
			view.MCPMode = sync.MCPMode
			view.MCPServices = copySyncMCPServices(sync.MCPServices)
		}
	}
	if sync.Connection != nil {
		connection := *sync.Connection
		view.Connection = &connection
	}
	return view
}

func syncLastSyncView(summary *ResultSummary) *SyncResultView {
	if summary == nil {
		return nil
	}
	copied := copyResultSummary(*summary)
	for index := range copied.Items {
		fillSyncItemPresentation(&copied.Items[index])
	}
	view := &SyncResultView{
		At:                copied.At,
		Status:            copied.Status,
		Label:             syncOverallLabel(copied.Status),
		Detail:            copied.Detail,
		CredentialVersion: copied.CredentialVersion,
		Pending:           copied.Pending || copied.Status == SyncResultPending,
		Targets:           copied.Targets,
		Contents:          copied.Contents,
		Items:             copied.Items,
	}
	if view.Pending {
		view.Label = syncPendingLabel
	}
	seenRestore := make(map[string]bool)
	for _, item := range copied.Items {
		if item.Result == SyncResultWritten {
			view.WrittenCount++
		}
		for _, path := range item.RestoreFailedFiles {
			if !seenRestore[path] {
				seenRestore[path] = true
				view.RestoreFailedFiles = append(view.RestoreFailedFiles, path)
			}
		}
	}
	view.RestoreFailed = len(view.RestoreFailedFiles) > 0
	return view
}

func cloneSyncItemResults(items []SyncItemResult) []SyncItemResult {
	if items == nil {
		return nil
	}
	out := make([]SyncItemResult, len(items))
	for index, item := range items {
		out[index] = copySyncItemResult(item)
	}
	return out
}

func cloneSyncOperationResult(result *SyncOperationResult) *SyncOperationResult {
	if result == nil {
		return nil
	}
	copied := *result
	copied.Targets = cloneSyncItemResults(result.Targets)
	return &copied
}

func syncCurrentConnectionBinding(cfg Config, snapshot State) SyncConnectionBinding {
	mode := magpieModeOf(snapshot)
	binding := SyncConnectionBinding{Mode: mode}
	switch mode {
	case ConnectionModeTakeover:
		if saved := snapshot.Connections.Magpie.Saved; saved != nil {
			binding.Target = saved.Target
			binding.CredentialVersion = saved.CredentialVersion
		}
	case ConnectionModeInherited:
		raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
		if target, _, err := ParseMagpieTarget(raw); err == nil {
			binding.Target = target
		}
	}
	return binding
}

func syncConnectionBindingsEqual(left, right SyncConnectionBinding) bool {
	return left.Mode == right.Mode && left.Target == right.Target && left.CredentialVersion == right.CredentialVersion
}

func (c *RuntimeController) syncPendingForSnapshot(snapshot State) bool {
	if !syncScopeConfirmed(snapshot) {
		return false
	}
	current := syncCurrentConnectionBinding(c.cfg.withDefaults(), snapshot)
	return !syncConnectionBindingsEqual(*snapshot.Sync.Connection, current)
}

func syncBlockedFailure(info *FailureInfo) *FailureInfo {
	if info == nil {
		return nil
	}
	copied := *info
	copied.Reason = strings.ReplaceAll(copied.Reason, "发起 Magpie 查询或刷新", "同步工具配置")
	copied.NextStep = strings.ReplaceAll(copied.NextStep, "发起 Magpie 查询或刷新", "同步工具配置")
	return &copied
}

func syncModeSource(cfg Config, snapshot State, resolved magpieResolvedBinding) (mode, modeLabel, targetText, keySource string, keyConfigured bool, target CredentialTarget, targetValid bool) {
	mode = magpieModeOf(snapshot)
	switch mode {
	case ConnectionModeTakeover:
		modeLabel = webManagedSourceLabel(cfg.NativeMode)
		keySource = webManagedSourceLabel(cfg.NativeMode)
		if saved := snapshot.Connections.Magpie.Saved; saved != nil {
			if saved.Target.Validate() == nil {
				target = saved.Target
				targetValid = true
				targetText = DisplayMagpieTarget(saved.Target)
			}
			if saved.CredentialField != "" && saved.CredentialVersion > 0 {
				keyConfigured = resolved.Key != ""
			}
		}
	case ConnectionModeInherited:
		modeLabel = "环境变量"
		keySource = "环境变量"
		keyConfigured = strings.TrimSpace(cfg.Env("MAGPIE_API_KEY")) != ""
		raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
		if t, display, ok := magpieInheritedTarget(cfg); ok {
			target = t
			targetValid = true
			targetText = display
		} else if raw != "" {
			targetText = raw
		}
	case ConnectionModeDisabled:
		modeLabel = "已停用"
		keySource = "已停用"
	default:
		modeLabel = "未知"
		keySource = "未配置"
	}
	return mode, modeLabel, targetText, keySource, keyConfigured, target, targetValid
}

func (c *RuntimeController) syncEntryAndSource(snapshot State, resolved magpieResolvedBinding, resolveFailure *FailureInfo, query *MagpieQueryView, queryFailure *FailureInfo, models *MagpieModelsView, renderModels []render.Model, modelsFailure *FailureInfo, blocked *FailureInfo) (SyncEntryView, SyncSourceView) {
	cfg := c.cfg.withDefaults()
	mode, modeLabel, targetText, keySource, keyConfigured, target, targetValid := syncModeSource(cfg, snapshot, resolved)
	addressValid := false
	if (mode == ConnectionModeInherited || mode == ConnectionModeTakeover) && targetValid {
		addressValid = validateCredentialTargetLocally(cfg, mode, target) == nil
	}
	queryReady := query != nil && queryFailure == nil
	modelsReady := models != nil && modelsFailure == nil
	keyReadOnly := queryReady && query.ReadOnly
	source := SyncSourceView{
		Mode:          mode,
		ModeLabel:     modeLabel,
		Target:        targetText,
		KeyConfigured: keyConfigured,
		KeySource:     keySource,
		KeyReadOnly:   keyReadOnly,
		AddressValid:  addressValid,
		QueryReady:    queryReady,
		ModelsReady:   modelsReady,
	}
	now := c.cfg.Now()
	if queryReady {
		source.QueryAt = query.At
		formatted := formatSyncTime(query.At, now)
		source.QueryAtText = formatted.Display
		source.QueryAtTitle = formatted.Title
		source.QueryAtDatetime = formatted.Datetime
	}
	if modelsReady {
		source.ModelsAt = models.At
		formatted := formatSyncTime(models.At, now)
		source.ModelsAtText = formatted.Display
		source.ModelsAtTitle = formatted.Title
		source.ModelsAtDatetime = formatted.Datetime
		source.ModelsCount = len(renderModels)
	}
	source.Reconcile = c.syncReconcileViewForSnapshot(snapshot)
	source.ClaudeMCP = c.syncClaudeMCPView(snapshot)
	entry := SyncEntryView{
		KeyConfigured: keyConfigured,
		KeyReadOnly:   keyReadOnly,
		QueryReady:    queryReady,
		ModelsReady:   modelsReady,
		AddressValid:  addressValid,
	}
	failure := syncBlockedFailure(blocked)
	if failure == nil && resolveFailure != nil {
		copied := *resolveFailure
		failure = &copied
	}
	if failure == nil && !addressValid {
		class := "地址不可用"
		reason := "当前 Magpie 地址不能用于配置同步。"
		next := "请在 Magpie 页面修改服务根地址后重试。"
		if mode == ConnectionModeInherited {
			raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
			if _, _, ok := magpieInheritedTarget(cfg); ok && raw != "" {
				reason = "MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置不受影响。"
				next = "需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理访问的地址。"
			} else {
				reason = "MAGPIE_BASE_URL 不是有效的 HTTP 或 HTTPS 服务根地址。"
				next = "请部署者修正环境变量，或在页面保存连接接管配置。"
			}
		}
		info := magpieFailure(class, reason, next)
		failure = &info
	}
	if failure == nil && queryFailure != nil {
		copied := *queryFailure
		failure = &copied
	}
	if failure == nil && query == nil {
		info := magpieFailure("尚未查询", "尚未查询密钥，无法同步工具配置。", "请稍后重试，系统会自动查询密钥。")
		failure = &info
	}
	if failure == nil && query.ReadOnly {
		info := magpieFailure("只读密钥", "当前密钥只读，不能用于同步工具配置。", "请更换为可写入的密钥并重新查询。")
		failure = &info
	}
	entry.Failure = failure
	entry.Blocked = failure != nil
	entry.Ready = failure == nil
	entry.GoSync = blocked == nil && keyConfigured && !keyReadOnly && addressValid && !syncScopeConfirmed(snapshot)
	entry.Kind = syncEntryKindFor(cfg, mode, source, entry, blocked)
	return entry, source
}

func syncEntryKindFor(cfg Config, mode string, source SyncSourceView, entry SyncEntryView, blocked *FailureInfo) string {
	if blocked != nil {
		return syncEntryKindPageReadOnly
	}
	if mode == ConnectionModeDisabled {
		return syncEntryKindDisabled
	}
	if mode == ConnectionModeInherited {
		raw := strings.TrimSpace(cfg.Env("MAGPIE_BASE_URL"))
		if raw != "" && !source.AddressValid {
			return syncEntryKindAddressInvalid
		}
	}
	if !source.KeyConfigured {
		return syncEntryKindNoKey
	}
	if source.KeyReadOnly {
		return syncEntryKindReadOnly
	}
	if !source.AddressValid {
		if mode == ConnectionModeInherited || mode == ConnectionModeTakeover {
			return syncEntryKindAddressInvalid
		}
		return syncEntryKindPageReadOnly
	}
	if mode != ConnectionModeInherited && mode != ConnectionModeTakeover {
		return syncEntryKindPageReadOnly
	}
	return syncEntryKindForm
}

func syncToolNames(targets []string) []string {
	names := make([]string, 0, len(targets))
	for _, tool := range targets {
		names = append(names, syncToolDisplayName(tool))
	}
	return names
}

func (v SyncPageView) HeaderLabel() string {
	if v.PendingSync {
		return "待同步"
	}
	return v.LastSyncLabel()
}

func (v SyncPageView) HeaderTone() string {
	if v.PendingSync {
		return "warn"
	}
	return v.LastSyncTone()
}

// LastSyncLabel is the outcome of the last sync write, independent of the
// 待同步 marker shown above it when the connection changed afterwards.
func (v SyncPageView) LastSyncLabel() string {
	if v.LastSync == nil {
		return "尚未同步"
	}
	if v.LastSync.Pending {
		return syncPendingLabel
	}
	switch v.LastSync.Status {
	case SyncStatusWritten:
		count := v.LastSync.WrittenCount
		if count == 0 {
			for _, item := range v.LastSync.Items {
				if item.Result == SyncResultWritten {
					count++
				}
			}
		}
		return fmt.Sprintf("%d 款已写入", count)
	case SyncStatusPartial:
		return "部分完成"
	case SyncStatusUnwritten:
		return "未写入"
	case SyncStatusUnchanged:
		return "已是最新"
	default:
		if v.LastSync.Label != "" {
			return v.LastSync.Label
		}
		return v.LastSync.Status
	}
}

func (v SyncPageView) LastSyncTone() string {
	if v.LastSync == nil {
		return ""
	}
	if v.LastSync.Pending {
		return "warn"
	}
	switch v.LastSync.Status {
	case SyncStatusWritten:
		return "ok"
	case SyncStatusPartial, SyncStatusUnwritten:
		return "warn"
	default:
		return ""
	}
}

func (v SyncPageView) LastSyncToolList() string {
	if v.LastSync == nil {
		return ""
	}
	targets := v.LastSync.Targets
	if len(targets) == 0 {
		for _, item := range v.LastSync.Items {
			targets = append(targets, item.Tool)
		}
	}
	if len(targets) == 0 {
		return "未选择工具"
	}
	return strings.Join(syncToolNames(targets), "、")
}

func (v SyncPageView) ShowResultLink() bool {
	if v.LastSync == nil {
		return false
	}
	if v.LastSync.Pending {
		return true
	}
	return v.LastSync.Status == SyncStatusPartial || v.LastSync.Status == SyncStatusUnwritten
}

func (v SyncPageView) ModelOptions() []SyncModelOption {
	return append([]SyncModelOption(nil), v.Models...)
}

func (v SyncPageView) ScopeTargetChecked(tool string) bool {
	if v.ConfirmedScope == nil {
		return false
	}
	for _, item := range v.ConfirmedScope.Targets {
		if item == tool {
			return true
		}
	}
	return false
}

func (v SyncPageView) ScopeContentChecked(content string) bool {
	if v.ConfirmedScope == nil {
		return false
	}
	for _, item := range v.ConfirmedScope.Contents {
		if item == content {
			return true
		}
	}
	return false
}

func (v SyncPageView) ScopeChangeDefaultChecked() bool {
	return v.ConfirmedScope != nil && v.ConfirmedScope.ChangeDefault
}

func (v SyncPageView) ScopeDefaultModelSelected(id string) bool {
	return v.ConfirmedScope != nil && v.ConfirmedScope.ChangeDefault && v.ConfirmedScope.DefaultModel == id
}

func (v SyncPageView) PreselectedDefaultModel() string {
	if v.ConfirmedScope == nil || !v.ConfirmedScope.ChangeDefault {
		return ""
	}
	for _, model := range v.Models {
		if model.ID == v.ConfirmedScope.DefaultModel {
			return model.ID
		}
	}
	return ""
}

func (v SyncPageView) ShowDefaultRow() bool {
	if v.ConfirmedScope == nil {
		return true
	}
	return v.ScopeContentChecked("models")
}

func (v SyncPageView) ScopePreviewDisabled() bool {
	return v.ScopePreviewReason() != "预览不会写入文件。"
}

func (v SyncPageView) ScopePreviewReason() string {
	if len(v.ConfirmedScopeTargets()) == 0 {
		return "请至少选择一款工具。"
	}
	if len(v.ConfirmedScopeContents()) == 0 {
		return "请至少选择一类同步内容。"
	}
	if !v.Entry.QueryReady {
		if v.Entry.Failure != nil && v.Entry.Failure.Class != "尚未查询" {
			return "密钥查询失败，请点击来源卡片的重试。"
		}
		return "正在自动查询密钥，请稍候。"
	}
	if v.ScopeContentChecked("models") && !v.Source.ModelsReady {
		return "正在自动刷新模型目录，请稍候或只同步 MCP。"
	}
	if v.ScopeChangeDefaultChecked() && v.PreselectedDefaultModel() == "" {
		return "请选择要切换到的默认模型。"
	}
	return "预览不会写入文件。"
}

func (v SyncPageView) ConfirmedScopeTargets() []string {
	if v.ConfirmedScope == nil {
		return nil
	}
	return v.ConfirmedScope.Targets
}

func (v SyncPageView) ConfirmedScopeContents() []string {
	if v.ConfirmedScope == nil {
		return nil
	}
	return v.ConfirmedScope.Contents
}

func syncRefusalLabel(class string) string {
	return render.RefusalClass(class).Label()
}

func syncKeyStatusText(status string) string {
	switch status {
	case ToolKeyStatusAvailable:
		return "任务密钥可用"
	case ToolKeyStatusBlocked, "missing", "mismatch":
		return "任务密钥不可用"
	default:
		return "任务密钥需重新同步"
	}
}

func syncKeyStatusHint(status string) string {
	switch status {
	case ToolKeyStatusVerificationRequired:
		return "任务密钥可用性：需重新同步。请在配置同步页重新预览并写入 DSH、Codex，回读通过后新启动的任务才会取得密钥。"
	case ToolKeyStatusBlocked, "missing", "mismatch":
		return "任务密钥可用性：不可用。请按同步结果重新同步工具配置，回读通过后新启动的任务才会取得密钥。"
	default:
		return ""
	}
}

func syncResultNextStep(item SyncItemResult) string {
	switch item.Result {
	case SyncResultBlocked:
		return "修正后重新预览，或取消选择 " + syncToolDisplayName(item.Tool) + "。"
	case SyncResultUnwritten, SyncResultRecovered:
		return "请检查目录权限、磁盘空间或文件占用情况后重试。"
	case SyncResultRestoreFailed:
		return "请根据恢复失败的文件路径手动恢复原文件。"
	default:
		return ""
	}
}

// SyncResultNextStep returns the server-generated next-step copy for one
// result row.
func SyncResultNextStep(item SyncItemResult) string {
	if item.NextStep != "" {
		return item.NextStep
	}
	return syncResultNextStep(item)
}

func syncSentence(text string) string {
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}
	if strings.HasSuffix(text, "。") || strings.HasSuffix(text, "！") || strings.HasSuffix(text, "？") {
		return text
	}
	return text + "。"
}

var syncChinesePattern = regexp.MustCompile(`[\p{Han}]`)

func syncDisplayPath(path string) string {
	path = filepath.ToSlash(strings.TrimSpace(path))
	for _, marker := range []string{"/.claude.json", "/.claude/", "/.codex/", "/.dsh/", "/.claude", "/.codex", "/.dsh"} {
		if index := strings.Index(path, marker); index >= 0 {
			return "~" + path[index:]
		}
	}
	return path
}

func syncPathsIn(text string) []string {
	var paths []string
	for index := 0; index < len(text); index++ {
		if text[index] != '/' {
			continue
		}
		if index > 0 && (text[index-1] == '/' || text[index-1] == ':') {
			continue
		}
		if index+1 >= len(text) {
			continue
		}
		next := text[index+1]
		if !((next >= 'A' && next <= 'Z') || (next >= 'a' && next <= 'z') || (next >= '0' && next <= '9') || next == '.' || next == '_') {
			continue
		}
		end := index + 1
		for end < len(text) {
			ch := text[end]
			if ch == ' ' || ch == '\t' || ch == '\n' || ch == ':' || ch == ';' || ch == '(' || ch == ')' || ch == ',' || ch == '"' || ch == '\'' {
				break
			}
			end++
		}
		path := strings.TrimRight(text[index:end], ".,")
		if len(path) > 1 {
			paths = append(paths, path)
			index = end - 1
		}
	}
	return paths
}

func syncExtractPath(text string) string {
	paths := syncPathsIn(text)
	for _, candidate := range paths {
		if syncDisplayPath(candidate) != candidate {
			return candidate
		}
	}
	if len(paths) > 0 {
		return paths[0]
	}
	return ""
}

func sanitizeSyncReasonDetail(detail string) string {
	detail = strings.TrimSpace(detail)
	for _, suffix := range []string{"; leaving", "; fix the YAML", "; fix the config", "; remove or update"} {
		if index := strings.Index(detail, suffix); index >= 0 {
			detail = strings.TrimSpace(detail[:index])
		}
	}
	paths := syncPathsIn(detail)
	for _, path := range paths {
		detail = strings.ReplaceAll(detail, path, "")
	}
	detail = strings.Join(strings.Fields(detail), " ")
	detail = strings.Trim(detail, " ;:,，。")
	return detail
}

func syncReasonCategory(item SyncItemResult, raw string) string {
	if item.Class != "" {
		if label := render.RefusalClass(item.Class).Label(); label != "" {
			return label
		}
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "cannot parse"), strings.Contains(lower, "parse yaml"), strings.Contains(lower, "parse toml"), strings.Contains(lower, "parse json"), strings.Contains(lower, "invalid json"), strings.Contains(lower, "invalid toml"), strings.Contains(lower, "invalid yaml"):
		return "无法解析"
	case strings.Contains(lower, "would send existing credential"), strings.Contains(lower, "credential"):
		return "凭据冲突"
	case strings.Contains(lower, "readback mismatch"):
		return "回读不一致"
	case strings.Contains(lower, "readback failed"):
		return "回读失败"
	case strings.Contains(lower, "permission denied"), strings.Contains(lower, "not writable"), strings.Contains(lower, "read-only"), strings.Contains(lower, "operation not permitted"), strings.Contains(lower, "mkdir"), strings.Contains(lower, "directory"):
		return "目录不可写"
	case strings.Contains(lower, "refusing"), strings.Contains(lower, "unsafe"), strings.Contains(lower, "symlink"), strings.Contains(lower, "non-regular"):
		return "无法安全修改"
	default:
		return "无法写入"
	}
}

func syncReasonDisplay(item SyncItemResult) string {
	raw := strings.TrimSpace(item.Reason)
	if raw == "" {
		return ""
	}
	if syncChinesePattern.MatchString(raw) {
		for _, path := range syncPathsIn(raw) {
			if display := syncDisplayPath(path); display != path {
				raw = strings.ReplaceAll(raw, path, display)
			}
		}
		return strings.TrimRight(raw, "。")
	}
	path := ""
	detail := ""
	category := ""
	lower := strings.ToLower(raw)
	switch {
	case strings.HasPrefix(raw, "cannot parse "):
		path, detail = splitSyncReasonPath(raw[len("cannot parse "):])
		category = "无法解析"
	case strings.HasPrefix(raw, "cannot update the Codex model catalog at "):
		path, detail = splitSyncReasonPath(raw[len("cannot update the Codex model catalog at "):])
		if strings.Contains(lower, "generated catalog is invalid") || strings.Contains(lower, "not a json object") {
			category = "无法安全修改"
		} else {
			category = "无法写入"
		}
	case strings.HasPrefix(raw, "cannot write "):
		path, detail = splitSyncReasonPath(raw[len("cannot write "):])
		category = syncReasonCategory(item, raw)
	case strings.HasPrefix(raw, "cannot read "):
		path, detail = splitSyncReasonPath(raw[len("cannot read "):])
		category = syncReasonCategory(item, raw)
	case strings.HasPrefix(raw, "cannot inspect "):
		path, detail = splitSyncReasonPath(raw[len("cannot inspect "):])
		category = syncReasonCategory(item, raw)
	case strings.HasPrefix(raw, "readback mismatch for "):
		path = strings.TrimSpace(strings.TrimPrefix(raw, "readback mismatch for "))
		category = "回读不一致"
	case strings.HasPrefix(raw, "readback failed for "):
		path, detail = splitSyncReasonPath(raw[len("readback failed for "):])
		category = "回读失败"
	case strings.HasPrefix(raw, "refusing to replace unsafe target "):
		path = strings.TrimSpace(strings.TrimPrefix(raw, "refusing to replace unsafe target "))
		category = "无法安全修改"
	case strings.HasPrefix(raw, "refusing to write "):
		rest := raw[len("refusing to write "):]
		if strings.HasPrefix(rest, "non-regular target ") {
			path = strings.TrimSpace(strings.TrimPrefix(rest, "non-regular target "))
			category = "无法安全修改"
		} else if strings.HasPrefix(rest, "non-regular file ") {
			path = strings.TrimSpace(strings.TrimPrefix(rest, "non-regular file "))
			category = "无法安全修改"
		} else if strings.HasPrefix(rest, "under symlink directory ") || strings.HasPrefix(rest, "under non-directory ") {
			path = strings.TrimSpace(rest[strings.Index(rest, "directory ")+len("directory "):])
			category = "无法安全修改"
		} else {
			path, detail = splitSyncReasonPath(rest)
			category = syncReasonCategory(item, raw)
		}
	case strings.HasPrefix(raw, "skipping "):
		rest := raw[len("skipping "):]
		if index := strings.Index(rest, " update:"); index >= 0 {
			path = strings.TrimSpace(rest[:index])
			detail = strings.TrimSpace(rest[index+len(" update:"):])
		} else if index := strings.Index(rest, ":"); index >= 0 {
			first := strings.TrimSpace(rest[:index])
			detail = strings.TrimSpace(rest[index+1:])
			if candidate := syncExtractPath(first); candidate != "" {
				path = candidate
			} else if strings.Contains(first, "/") {
				path = first
			}
		}
		category = syncReasonCategory(item, raw)
	case strings.Contains(lower, "not writable") || strings.HasPrefix(raw, "mkdir"):
		path = syncExtractPath(raw)
		if index := strings.Index(raw, ":"); index >= 0 {
			detail = strings.TrimSpace(raw[index+1:])
		}
		category = "目录不可写"
	case strings.HasPrefix(raw, "readback mismatch"):
		category = "回读不一致"
	case strings.HasPrefix(raw, "readback failed"):
		category = "回读失败"
	default:
		path = syncExtractPath(raw)
		category = syncReasonCategory(item, raw)
		if index := strings.Index(raw, ": "); index >= 0 {
			detail = strings.TrimSpace(raw[index+2:])
		}
	}
	if path != "" && detail != "" && syncChinesePattern.MatchString(detail) {
		detail = strings.TrimRight(detail, "。")
	}
	if detail != "" && strings.Contains(lower, "would send existing credential key(s)") {
		detail = "已有凭据会发送到新地址"
	}
	detail = sanitizeSyncReasonDetail(detail)
	if path != "" {
		out := syncDisplayPath(path)
		if category != "" {
			out += " " + category
		}
		if detail != "" {
			out += "（" + detail + "）"
		}
		return out
	}
	if category != "" {
		if detail != "" {
			return category + "（" + detail + "）"
		}
		return category
	}
	return strings.TrimRight(raw, "。")
}

func splitSyncReasonPath(rest string) (string, string) {
	rest = strings.TrimSpace(rest)
	if index := strings.Index(rest, ": "); index >= 0 {
		prefix := strings.TrimSpace(rest[:index])
		detail := strings.TrimSpace(rest[index+2:])
		if strings.Contains(prefix, "/") {
			return prefix, detail
		}
		return syncExtractPath(rest), detail
	}
	if index := strings.Index(rest, ":"); index >= 0 {
		prefix := strings.TrimSpace(rest[:index])
		detail := strings.TrimSpace(rest[index+1:])
		if strings.Contains(prefix, "/") {
			return prefix, detail
		}
		return syncExtractPath(rest), detail
	}
	return syncExtractPath(rest), ""
}

func syncClaudeWriteFiles(files []string) []string {
	var out []string
	seen := make(map[string]bool)
	for _, file := range files {
		if strings.TrimSpace(file) == "" {
			continue
		}
		display := syncDisplayPath(file)
		if !strings.HasSuffix(display, "/.claude.json") && !strings.HasSuffix(display, "/.claude/settings.json") {
			continue
		}
		if !seen[display] {
			seen[display] = true
			out = append(out, display)
		}
	}
	return out
}

func syncItemPresentation(item SyncItemResult) string {
	name := syncToolDisplayName(item.Tool)
	switch item.Result {
	case SyncResultPending:
		return "连接中断，没有收到写入结果。请先核对工具文件，不要立即重试。"
	case SyncResultWritten:
		if item.Tool == "claude" {
			desc := "回读通过 · 生效未验证。运行中的任务没有中断，重启 " + name + " 后生效。"
			files := syncClaudeWriteFiles(item.Files)
			if len(files) > 0 {
				desc += "已写入明文 Key：" + strings.Join(files, "、") + "。"
				for _, file := range files {
					if strings.HasSuffix(file, "/.claude.json") {
						desc += "容器内的 MCP 文件在容器重建后会丢失。"
						break
					}
				}
			}
			return desc
		}
		return syncTaskWrittenPresentation(item, name)
	case SyncResultUnchanged:
		if isTaskTool(item.Tool) {
			desc := "配置已写入；内容已是最新，文件没有改动。"
			if item.KeyStatus == ToolKeyStatusAvailable {
				return desc + "任务密钥可用。"
			}
			desc += "任务密钥不可用。"
			if detail := strings.TrimSpace(item.KeyDetail); detail != "" {
				desc += "原因：" + syncSentence(detail)
			}
			return desc + "请重新同步工具配置。"
		}
		return "内容已是最新，文件没有改动。"
	case SyncResultSkipped:
		return "暂不能写入，文件没有改动。"
	case SyncResultRecovered:
		desc := "写入中途失败，已改动的原文件已恢复。"
		if reason := syncReasonDisplay(item); reason != "" {
			desc += "原因：" + syncSentence(reason)
		}
		return desc
	case SyncResultUnwritten:
		reason := syncReasonDisplay(item)
		if reason == "" {
			reason = "写入失败"
		}
		return syncSentence(reason) + "文件没有改动。"
	case SyncResultRestoreFailed:
		desc := "恢复失败，原文件没能恢复。"
		if reason := syncReasonDisplay(item); reason != "" {
			desc += "原因：" + syncSentence(reason)
		}
		return desc
	case SyncResultBlocked:
		desc := "暂不能写入，文件没有改动。"
		if reason := syncReasonDisplay(item); reason != "" {
			desc += "原因：" + syncSentence(reason)
		}
		return desc
	default:
		return syncSentence(syncReasonDisplay(item))
	}
}

func syncTaskWrittenPresentation(item SyncItemResult, name string) string {
	desc := "回读通过 · 配置已写入。"
	if item.KeyStatus == ToolKeyStatusAvailable {
		return desc + "任务密钥可用。运行中的任务没有中断，重启 " + name + " 后生效。"
	}
	desc += "任务密钥不可用。"
	if detail := strings.TrimSpace(item.KeyDetail); detail != "" {
		desc += "原因：" + syncSentence(detail)
	}
	desc += "请重新同步工具配置。运行中的任务没有中断，重启 " + name + " 后生效。"
	return desc
}

const symlinkRefusalPhrase = "检测到符号链接路径，为避免越界写入已拒绝同步"

func isSymlinkRefusal(class, reason string) bool {
	lower := strings.ToLower(reason)
	if !strings.Contains(lower, "symlink") && !strings.Contains(reason, "符号链接") {
		return false
	}
	if class == "" {
		return true
	}
	return class == string(render.RefusalPath)
}

func planHasSymlinkRefusal(plan *render.SyncPlan) bool {
	if plan == nil {
		return false
	}
	for _, target := range plan.Targets {
		if isSymlinkRefusal(target.BlockedClass, target.BlockedReason) {
			return true
		}
		for _, refusal := range target.Refusals {
			if isSymlinkRefusal(string(refusal.Class), refusal.Reason) {
				return true
			}
		}
		for _, file := range target.Files {
			if file.Refusal != nil && isSymlinkRefusal(string(file.Refusal.Class), file.Refusal.Reason) {
				return true
			}
		}
	}
	for _, warning := range plan.Warnings {
		lower := strings.ToLower(warning)
		if strings.Contains(lower, "symlink") || strings.Contains(warning, "符号链接") {
			return true
		}
	}
	return false
}

func fillSyncItemPresentation(item *SyncItemResult) {
	if item.Description == "" {
		item.Description = syncItemPresentation(*item)
	}
	if isSymlinkRefusal(item.Class, item.Reason) && !strings.Contains(item.Description, symlinkRefusalPhrase) {
		item.Description = strings.TrimRight(item.Description, "。；; ") + "；" + symlinkRefusalPhrase + "。"
	}
	if item.NextStep == "" {
		item.NextStep = syncResultNextStep(*item)
	}
}

// SyncResultRowDescription returns the server-generated description for one
// result row. The API also includes the same string in each item's
// description field so the browser never composes this copy itself.
func SyncResultRowDescription(item SyncItemResult) string {
	if item.Description != "" {
		return item.Description
	}
	return syncItemPresentation(item)
}

func SyncResultToolLabel(tool string) string {
	return syncToolDisplayName(tool)
}

func SyncResultBadgeClass(result string) string {
	switch result {
	case SyncResultWritten:
		return "ok"
	case SyncResultRecovered, SyncResultUnwritten, SyncResultPending, SyncResultBlocked:
		return "warn"
	case SyncResultRestoreFailed:
		return "err"
	default:
		return ""
	}
}

func SyncResultBadgeLabel(result string) string {
	return syncResultLabel(result)
}

func SyncResultKeyHint(item SyncItemResult) string {
	if !isTaskTool(item.Tool) {
		return ""
	}
	if item.KeyStatus == ToolKeyStatusAvailable {
		return ""
	}
	if item.KeyStatus == "" {
		return ""
	}
	if detail := strings.TrimSpace(item.KeyDetail); detail != "" {
		return "任务密钥可用性：不可用。" + syncSentence(detail) + "请重新同步工具配置。"
	}
	return syncKeyStatusHint(item.KeyStatus)
}

func (v SyncPageView) ResultItems() []SyncItemResult {
	if v.LastSync == nil {
		return nil
	}
	return v.LastSync.Items
}

func (v SyncPageView) ResultPending() bool {
	return v.LastSync != nil && v.LastSync.Pending
}

func (v SyncPageView) ResultRestoreFailedPaths() []string {
	if v.LastSync == nil {
		return nil
	}
	return v.LastSync.RestoreFailedFiles
}

func (v SyncPageView) ResultRetryTool() string {
	if v.LastSync == nil {
		return ""
	}
	for _, item := range v.LastSync.Items {
		if item.Result == SyncResultRecovered || item.Result == SyncResultRestoreFailed {
			return item.Tool
		}
	}
	return ""
}

func (v SyncPageView) ResultRetryToolLabel() string {
	return syncToolDisplayName(v.ResultRetryTool())
}

func (v SyncPageView) ResultRestoreFailedItems() []SyncItemResult {
	if v.LastSync == nil {
		return nil
	}
	var items []SyncItemResult
	for _, item := range v.LastSync.Items {
		if item.Result == SyncResultRestoreFailed {
			items = append(items, item)
		}
	}
	return items
}

func (v SyncPageView) ResultSummaryText() string {
	if v.LastSync == nil {
		return "尚无同步结果。"
	}
	if v.LastSync.Pending {
		timeText := v.LastSync.At
		if formatted := formatSyncTime(v.LastSync.At, time.Time{}); formatted.Display != "" {
			timeText = formatted.Display
		}
		return "上次同步 " + timeText + " · 结果待核实"
	}
	parts := make([]string, 0, len(v.LastSync.Items))
	for _, item := range v.LastSync.Items {
		parts = append(parts, syncToolDisplayName(item.Tool)+" "+syncResultLabel(item.Result))
	}
	return strings.Join(parts, "；")
}

func syncResultRestoreFailureText(item SyncItemResult) string {
	name := syncToolDisplayName(item.Tool)
	paths := append([]string(nil), item.RestoreFailedFiles...)
	if len(paths) == 0 {
		return name + " 的原文件没能恢复。修复之前不要重试同步。"
	}
	return name + " 的原文件没能恢复：" + strings.Join(paths, "、") + "。修复之前不要重试同步。"
}

func (c *RuntimeController) syncDSHProfiles() ([]string, bool) {
	cfg := c.cfg.withDefaults()
	envValue := func(name string) string { return strings.TrimSpace(cfg.Env(name)) }
	home := envValue("HOME")
	if home == "" {
		home = cfg.Home
	}
	dshHome := envValue("DSH_HOME")
	if dshHome == "" {
		dshHome = filepath.Join(home, ".dsh")
	}
	if info, err := os.Lstat(dshHome); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, false
		}
	} else if !os.IsNotExist(err) {
		return nil, false
	}
	profilesRoot := filepath.Join(dshHome, "profiles")
	directories := make(map[string]string)
	profilesSafe := true
	if info, err := os.Lstat(profilesRoot); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, false
		}
		entries, readErr := os.ReadDir(profilesRoot)
		if readErr != nil {
			return nil, false
		}
		for _, entry := range entries {
			name := entry.Name()
			if entry.Type()&os.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			directory := filepath.Join(profilesRoot, name)
			if name == "multica" || syncDSHProfileEligible(directory) {
				directories[name] = directory
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, false
	}
	if profilesSafe {
		if _, exists := directories["multica"]; !exists {
			directories["multica"] = filepath.Join(profilesRoot, "multica")
		}
	}
	names := make([]string, 0, len(directories))
	for name := range directories {
		names = append(names, name)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return nil, false
	}
	return names, true
}

func syncDSHProfileEligible(directory string) bool {
	raw, err := os.ReadFile(filepath.Join(directory, "package.json"))
	if err != nil {
		return false
	}
	var data map[string]any
	if err := json.Unmarshal(raw, &data); err != nil {
		return false
	}
	dsh, _ := data["dsh"].(map[string]any)
	profile, _ := dsh["profile"].(map[string]any)
	bundles, _ := profile["bundles"].([]any)
	for _, bundle := range bundles {
		if text, ok := bundle.(string); ok && text == "@deepseek-ai/dsh-base" {
			return true
		}
	}
	return false
}

func (c *RuntimeController) syncPageView(sessionID string) SyncPageView {
	view := SyncPageView{NativeMode: c.cfg.NativeMode}
	view.DSHProfiles, view.DSHProfilesAvailable = c.syncDSHProfiles()
	blocked := c.magpieOperationBlocked()
	var snapshot State
	var snapErr error
	if c.stateErr != nil {
		snapErr = c.stateErr
	} else {
		snapshot, snapErr = c.store.Snapshot()
	}
	if snapErr != nil {
		failure := syncBlockedFailure(blocked)
		if failure == nil {
			info := magpieFailure("状态存储只读", "状态存储只读，无法读取同步状态。", "请从备份恢复状态后重启服务。")
			failure = &info
		}
		view.Entry = SyncEntryView{Blocked: true, Failure: failure}
		reconcileView := c.syncReconcileUnavailableView("状态存储只读，无法读取同步状态。")
		view.Source = SyncSourceView{Mode: magpieModeOf(snapshot), ModeLabel: "状态存储只读", AddressValid: false, Reconcile: reconcileView}
		view.Reconcile = reconcileView
		view.KeyAvailability = blockedToolKeyAvailability("状态存储只读，无法确认任务密钥可用性。")
		return view
	}
	resolved, resolveFailure := c.magpieResolveBinding(snapshot)
	if blocked != nil {
		view.KeyAvailability = blockedToolKeyAvailability(blocked.Reason)
	} else {
		view.KeyAvailability = c.syncToolKeyAvailability(snapshot, resolved, resolveFailure)
	}
	query, queryFailure := c.magpieCachedQuery(resolved.Binding)
	modelsSnapshot := c.magpieModelsSnapshot(resolved.Binding)
	models, renderModels, modelsFailure := modelsSnapshot.View, modelsSnapshot.RenderModels, modelsSnapshot.Failure
	entry, source := c.syncEntryAndSource(snapshot, resolved, resolveFailure, query, queryFailure, models, renderModels, modelsFailure, blocked)
	view.Entry = entry
	view.Source = source
	view.Reconcile = source.Reconcile
	view.ClaudeMCP = source.ClaudeMCP
	if models != nil && modelsFailure == nil {
		for _, model := range renderModels {
			option := SyncModelOption{ID: model.ID}
			if model.DisplayName != nil && strings.TrimSpace(*model.DisplayName) != "" {
				option.Name = strings.TrimSpace(*model.DisplayName)
			}
			view.Models = append(view.Models, option)
		}
	}
	view.ConfirmedScope = syncScopeFromState(snapshot.Sync)
	view.ScopeConfirmed = syncScopeConfirmed(snapshot)
	if resolved, resolveFailure := c.magpieResolveBinding(snapshot); resolveFailure == nil {
		scope := c.syncBuildMCPScopeView(snapshot, resolved)
		view.MCPScope = &scope
		if raw, err := json.Marshal(scope); err == nil {
			view.MCPScopeJSON = string(raw)
		}
	}
	view.LastSync = syncLastSyncView(snapshot.LastSync)
	if view.LastSync != nil {
		formatted := formatSyncTime(view.LastSync.At, c.cfg.Now())
		view.LastSync.AtText = formatted.Display
		view.LastSync.AtTitle = formatted.Title
		view.LastSync.AtDatetime = formatted.Datetime
		if view.NativeMode {
			for index := range view.LastSync.Items {
				view.LastSync.Items[index].Description = strings.ReplaceAll(
					view.LastSync.Items[index].Description,
					"容器内的 MCP 文件在容器重建后会丢失。",
					"",
				)
			}
		}
	}
	view.PendingSync = c.syncPendingForSnapshot(snapshot)
	if view.PendingSync {
		view.PendingSyncText = "待同步"
	}
	if op := c.ops.LatestSyncForSession(sessionID); op != nil {
		view.Operation = op
		view.Pending = op.Status == "running"
	}
	return view
}

func parseSyncSelection(rawTargets, rawContents []string, defaultModel string, overwriteUnmanaged bool) (syncSelection, error) {
	return parseSyncSelectionWithOptions(rawTargets, rawContents, defaultModel, overwriteUnmanaged, false, false)
}

func parseSyncSelectionAllowEmptyContents(rawTargets, rawContents []string, defaultModel string, overwriteUnmanaged bool) (syncSelection, error) {
	return parseSyncSelectionWithOptions(rawTargets, rawContents, defaultModel, overwriteUnmanaged, false, true)
}

func parseSyncSelectionWithOptions(rawTargets, rawContents []string, defaultModel string, overwriteUnmanaged, allowEmptyTargets, allowEmptyContents bool) (syncSelection, error) {
	if len(rawTargets) == 0 && !allowEmptyTargets {
		return syncSelection{}, errors.New("请至少选择一个工具。")
	}
	seenTargets := make(map[string]bool)
	for _, tool := range rawTargets {
		switch tool {
		case "dsh", "codex", "claude":
			if seenTargets[tool] {
				return syncSelection{}, errors.New("工具选择重复。")
			}
			seenTargets[tool] = true
		default:
			return syncSelection{}, errors.New("工具选择无效。")
		}
	}
	if len(rawContents) == 0 && !allowEmptyContents {
		return syncSelection{}, errors.New("请至少选择一项同步内容。")
	}
	seenContents := make(map[string]bool)
	for _, content := range rawContents {
		switch content {
		case "models", "mcp", "provider":
			if seenContents[content] {
				return syncSelection{}, errors.New("同步内容选择重复。")
			}
			seenContents[content] = true
		default:
			return syncSelection{}, errors.New("同步内容选择无效。")
		}
	}
	selection := syncSelection{DefaultModel: strings.TrimSpace(defaultModel), OverwriteUnmanaged: overwriteUnmanaged}
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if seenTargets[tool] {
			selection.Targets = append(selection.Targets, tool)
		}
	}
	for _, content := range []string{"models", "mcp", "provider"} {
		if seenContents[content] {
			selection.Contents = append(selection.Contents, content)
		}
	}
	selection.ChangeDefault = selection.DefaultModel != ""
	if selection.ChangeDefault {
		if !seenContents["models"] {
			return syncSelection{}, errors.New("仅同步 MCP 时不能切换默认模型。")
		}
	}
	if seenContents["mcp"] {
		selection.MCPLegacy = true
	}
	return selection, nil
}

func syncSelectionFromPayload(payload syncTokenPayload) syncSelection {
	selection := syncSelection{
		Targets:            append([]string(nil), payload.Targets...),
		Contents:           append([]string(nil), payload.Contents...),
		DefaultModel:       payload.DefaultModel,
		ChangeDefault:      payload.ChangeDefault,
		OverwriteUnmanaged: payload.OverwriteUnmanaged,
		MCPMode:            payload.MCPMode,
		MCPServices:        copySyncMCPServices(payload.MCPServices),
		MCPCleanup:         append([]string(nil), payload.MCPCleanup...),
		MCPLegacy:          payload.MCPLegacy,
	}
	if selection.Contents == nil {
		selection.Contents = []string{}
	}
	if syncSelectionHas(selection.Contents, "mcp") && selection.MCPMode == "" {
		selection.MCPLegacy = true
	}
	return selection
}

func syncSelectionView(selection syncSelection) SyncSelectionView {
	return SyncSelectionView{
		Targets:            append([]string(nil), selection.Targets...),
		Contents:           append([]string(nil), selection.Contents...),
		DefaultModel:       selection.DefaultModel,
		ChangeDefault:      selection.ChangeDefault,
		OverwriteUnmanaged: selection.OverwriteUnmanaged,
		MCPMode:            selection.MCPMode,
		MCPServices:        copySyncMCPServices(selection.MCPServices),
		MCPCleanup:         append([]string(nil), selection.MCPCleanup...),
		MCPLegacy:          selection.MCPLegacy,
	}
}

func syncSelectionHas(contents []string, item string) bool {
	for _, content := range contents {
		if content == item {
			return true
		}
	}
	return false
}

func syncValidateDefaultModel(selection syncSelection, models []render.Model) error {
	if !selection.ChangeDefault {
		return nil
	}
	for _, model := range models {
		if model.ID == selection.DefaultModel {
			return nil
		}
	}
	return errors.New("默认模型不在当前模型清单中，请重新选择或刷新模型。")
}

func syncModelSnapshotHash(models []render.Model) string {
	ordered := append([]render.Model(nil), models...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].ID < ordered[j].ID
	})
	hash := sha256.New()
	for _, model := range ordered {
		fmt.Fprintf(hash, "id:%s;", model.ID)
		if model.DisplayName != nil {
			fmt.Fprintf(hash, "name:%s;", *model.DisplayName)
		}
		if model.ContextWindow != nil {
			fmt.Fprintf(hash, "ctx:%d;", *model.ContextWindow)
		}
		if model.MaxTokens != nil {
			fmt.Fprintf(hash, "max:%d;", *model.MaxTokens)
		}
		fmt.Fprintf(hash, "in:%s;", strings.Join(model.Input, ","))
	}
	return hex.EncodeToString(hash.Sum(nil))
}

func syncTokenPayloadFor(selection syncSelection, connection SyncConnectionBinding, modelHash, fileFingerprint string) syncTokenPayload {
	return syncTokenPayload{
		Targets:            append([]string(nil), selection.Targets...),
		Contents:           append([]string(nil), selection.Contents...),
		DefaultModel:       selection.DefaultModel,
		ChangeDefault:      selection.ChangeDefault,
		OverwriteUnmanaged: selection.OverwriteUnmanaged,
		MCPMode:            selection.MCPMode,
		MCPServices:        copySyncMCPServices(selection.MCPServices),
		MCPCleanup:         append([]string(nil), selection.MCPCleanup...),
		MCPLegacy:          selection.MCPLegacy,
		Connection:         connection,
		ModelSnapshot:      modelHash,
		FileFingerprint:    fileFingerprint,
	}
}

func encodeSyncTokenPayload(payload syncTokenPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func decodeSyncTokenPayload(raw string) (syncTokenPayload, error) {
	var payload syncTokenPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		return syncTokenPayload{}, err
	}
	return payload, nil
}

func syncTokenPayloadsEqual(left, right syncTokenPayload) bool {
	if strings.Join(left.Targets, ",") != strings.Join(right.Targets, ",") ||
		strings.Join(left.Contents, ",") != strings.Join(right.Contents, ",") ||
		left.DefaultModel != right.DefaultModel || left.ChangeDefault != right.ChangeDefault ||
		left.OverwriteUnmanaged != right.OverwriteUnmanaged ||
		left.MCPMode != right.MCPMode || left.MCPLegacy != right.MCPLegacy ||
		!syncMCPServicesEqual(left.MCPServices, right.MCPServices) ||
		strings.Join(left.MCPCleanup, ",") != strings.Join(right.MCPCleanup, ",") ||
		left.ModelSnapshot != right.ModelSnapshot || left.FileFingerprint != right.FileFingerprint ||
		!syncConnectionBindingsEqual(left.Connection, right.Connection) {
		return false
	}
	return true
}

func syncMCPServicesEqual(left, right []SyncMCPService) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

// syncSelectionScopeChanged reports whether a new-style selection changes the
// confirmed scope even if no configuration file content changes. Legacy
// requests keep their historical no-op behavior.
func syncSelectionScopeChanged(snapshot State, selection syncSelection) bool {
	if selection.MCPLegacy {
		return false
	}
	if !syncScopeConfirmedState(snapshot.Sync) {
		return true
	}
	if strings.Join(snapshot.Sync.Targets, ",") != strings.Join(selection.Targets, ",") ||
		strings.Join(snapshot.Sync.Contents, ",") != strings.Join(selection.Contents, ",") ||
		snapshot.Sync.ChangeDefault != selection.ChangeDefault ||
		snapshot.Sync.DefaultModel != selection.DefaultModel {
		return true
	}
	if !syncSelectionHas(selection.Contents, "mcp") {
		return false
	}
	var oldMode string
	var oldServices []SyncMCPService
	if snapshot.Sync.MCPMode == "" {
		oldMode = syncMCPModeCustom
		oldServices = legacySyncMCPServices()
	} else {
		oldMode = snapshot.Sync.MCPMode
		oldServices = snapshot.Sync.MCPServices
	}
	if oldMode != selection.MCPMode {
		return true
	}
	return !syncMCPServicesEqual(oldServices, selection.MCPServices)
}

func syncConfirmBinding(sessionID, payload string) ConfirmBinding {
	return ConfirmBinding{SessionID: sessionID, Action: syncConfirmAction, Payload: payload}
}

var syncSecretTokenRE = regexp.MustCompile(`(?:sk-|mul_)[A-Za-z0-9_-]{8,}`)

func sanitizeSyncText(text, key string) string {
	if key != "" {
		text = strings.ReplaceAll(text, key, "***")
	}
	return syncSecretTokenRE.ReplaceAllString(text, "***")
}

func sanitizeSyncPlan(plan *render.SyncPlan, key string) {
	if plan == nil {
		return
	}
	for index := range plan.Warnings {
		plan.Warnings[index] = sanitizeSyncText(plan.Warnings[index], key)
	}
	for targetIndex := range plan.Targets {
		target := &plan.Targets[targetIndex]
		target.BlockedReason = sanitizeSyncText(target.BlockedReason, key)
		for refusalIndex := range target.Refusals {
			target.Refusals[refusalIndex].Reason = sanitizeSyncText(target.Refusals[refusalIndex].Reason, key)
		}
		for fileIndex := range target.Files {
			file := &target.Files[fileIndex]
			if file.Refusal != nil {
				file.Refusal.Reason = sanitizeSyncText(file.Refusal.Reason, key)
			}
			for rowIndex := range file.Rows {
				row := &file.Rows[rowIndex]
				row.Old = sanitizeSyncText(row.Old, key)
				row.New = sanitizeSyncText(row.New, key)
			}
		}
	}
}

func syncPreviewView(selection syncSelection, plan *render.SyncPlan, source SyncSourceView) *SyncPreviewView {
	preview := &SyncPreviewView{
		Selection: syncSelectionView(selection),
		Targets:   plan.Targets,
		Warnings:  append([]string(nil), plan.Warnings...),
		KeyStatus: plan.KeyStatus,
		Source:    source,
		Cleanup:   plan.CleanupCandidates(),
	}
	if planHasSymlinkRefusal(plan) {
		found := false
		for _, warning := range preview.Warnings {
			if strings.Contains(warning, symlinkRefusalPhrase) {
				found = true
				break
			}
		}
		if !found {
			preview.Warnings = append(preview.Warnings, symlinkRefusalPhrase+"。")
		}
	}
	for _, target := range plan.Targets {
		preview.TotalFiles += len(target.Files)
		preview.Changes += target.ChangedFiles
		if target.Blocked {
			preview.Blocked = true
		}
	}
	preview.HasChanges = preview.Changes > 0
	preview.RecheckRequired = syncPreviewRecheckRequired(plan)
	preview.Confirmable = preview.HasChanges || preview.RecheckRequired || preview.ScopeChanged
	preview.ScopeOnly = !preview.HasChanges && preview.ScopeChanged && !preview.Blocked
	return preview
}

// syncPreviewRecheckRequired reports whether a writable task tool (DSH or
// Codex) still needs its task-key binding re-verified even though no file
// content changes are pending. This lets the user confirm a no-op sync to run
// the address read-back and clear a stale blocked/unverified binding.
func syncPreviewRecheckRequired(plan *render.SyncPlan) bool {
	if plan == nil {
		return false
	}
	for _, target := range plan.Targets {
		if !isTaskTool(target.Tool) || target.Blocked {
			continue
		}
		if target.KeyStatus != "" && target.KeyStatus != ToolKeyStatusAvailable {
			return true
		}
	}
	return false
}

func syncSelectionHasNewMCPFields(selection syncSelection) bool {
	if selection.MCPLegacy {
		return false
	}
	return selection.MCPMode != "" || len(selection.MCPCleanup) > 0 || selection.MCPServices != nil
}

func syncSelectionMCPWork(snapshot State, selection syncSelection) bool {
	if selection.MCPLegacy {
		return false
	}
	if syncSelectionHas(selection.Contents, "mcp") {
		return true
	}
	if !syncSelectionHasNewMCPFields(selection) {
		return false
	}
	_, _, _, confirmed := syncMCPStatePrevious(snapshot)
	return confirmed
}
