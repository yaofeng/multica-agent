package web

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	syncConfirmAction = "sync_apply"
	syncChangedText   = "来源或文件有变化，已重新预览，请核对。"
	syncPendingLabel  = "结果待核实"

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
	Failure       *FailureInfo `json:"failure,omitempty"`
	KeyConfigured bool         `json:"key_configured"`
	KeyReadOnly   bool         `json:"key_read_only"`
	QueryReady    bool         `json:"query_ready"`
	ModelsReady   bool         `json:"models_ready"`
	AddressValid  bool         `json:"address_valid"`
	GoSync        bool         `json:"go_sync"`
}

type SyncSourceView struct {
	Mode          string `json:"mode"`
	ModeLabel     string `json:"mode_label"`
	Target        string `json:"target,omitempty"`
	KeyConfigured bool   `json:"key_configured"`
	KeySource     string `json:"key_source,omitempty"`
	KeyReadOnly   bool   `json:"key_read_only"`
	AddressValid  bool   `json:"address_valid"`
	QueryReady    bool   `json:"query_ready"`
	QueryAt       string `json:"query_at,omitempty"`
	ModelsReady   bool   `json:"models_ready"`
	ModelsAt      string `json:"models_at,omitempty"`
	ModelsCount   int    `json:"models_count"`
}

type SyncScopeView struct {
	Targets       []string               `json:"targets"`
	Contents      []string               `json:"contents"`
	ChangeDefault bool                   `json:"change_default_model"`
	DefaultModel  string                 `json:"default_model,omitempty"`
	Connection    *SyncConnectionBinding `json:"connection,omitempty"`
	ConfirmedAt   string                 `json:"confirmed_at,omitempty"`
}

type SyncResultView struct {
	At                 string           `json:"at"`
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
	Entry           SyncEntryView   `json:"entry"`
	Source          SyncSourceView  `json:"source"`
	ConfirmedScope  *SyncScopeView  `json:"confirmed_scope,omitempty"`
	LastSync        *SyncResultView `json:"last_sync,omitempty"`
	Operation       *Operation      `json:"operation,omitempty"`
	Pending         bool            `json:"pending"`
	PendingSync     bool            `json:"pending_sync"`
	PendingSyncText string          `json:"pending_sync_text,omitempty"`
	ScopeConfirmed  bool            `json:"scope_confirmed"`
}

type SyncSelectionView struct {
	Targets       []string `json:"targets"`
	Contents      []string `json:"contents"`
	DefaultModel  string   `json:"default_model,omitempty"`
	ChangeDefault bool     `json:"change_default_model,omitempty"`
}

type SyncPreviewView struct {
	Selection  SyncSelectionView   `json:"selection"`
	Targets    []render.TargetPlan `json:"targets"`
	Warnings   []string            `json:"warnings,omitempty"`
	KeyStatus  string              `json:"key_status,omitempty"`
	Source     SyncSourceView      `json:"source"`
	Changes    int                 `json:"changes"`
	TotalFiles int                 `json:"total_files"`
	HasChanges bool                `json:"has_changes"`
	Blocked    bool                `json:"blocked"`
}

type SyncPreviewResponse struct {
	Preview      *SyncPreviewView `json:"preview"`
	ConfirmToken string           `json:"confirm_token,omitempty"`
	Message      string           `json:"message,omitempty"`
	Unchanged    bool             `json:"unchanged,omitempty"`
}

type SyncOperationResult struct {
	Status  string           `json:"status"`
	Detail  string           `json:"detail,omitempty"`
	Targets []SyncItemResult `json:"targets"`
}

type syncSelection struct {
	Targets       []string
	Contents      []string
	DefaultModel  string
	ChangeDefault bool
}

type syncTokenPayload struct {
	Targets         []string              `json:"targets"`
	Contents        []string              `json:"contents"`
	DefaultModel    string                `json:"default_model,omitempty"`
	ChangeDefault   bool                  `json:"change_default_model,omitempty"`
	Connection      SyncConnectionBinding `json:"connection"`
	ModelSnapshot   string                `json:"model_snapshot,omitempty"`
	FileFingerprint string                `json:"file_fingerprint"`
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
		items = append(items, SyncItemResult{
			Tool:               target.Tool,
			Result:             target.Status,
			Class:              string(target.Class),
			Reason:             sanitizeSyncText(target.Reason, key),
			Files:              append([]string(nil), target.Files...),
			Restored:           target.Status == SyncResultRecovered,
			RestoreFailedFiles: append([]string(nil), target.RestoreFailedFiles...),
			KeyStatus:          target.KeyStatus,
		})
	}
	return items
}

func syncPendingItems(targets []string) []SyncItemResult {
	items := make([]SyncItemResult, 0, len(targets))
	for _, tool := range targets {
		items = append(items, SyncItemResult{Tool: tool, Result: SyncResultPending})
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
		case SyncResultWritten, SyncResultRecovered, SyncResultUnchanged:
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
	return sync.Connection != nil && sync.ConfirmedAt != "" && len(sync.Targets) > 0 && len(sync.Contents) > 0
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
		modeLabel = "Web 管理 · 重建后保留"
		keySource = "Web 管理 · 重建后保留"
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

func (c *RuntimeController) syncEntryAndSource(snapshot State, resolved magpieResolvedBinding, resolveFailure *FailureInfo, query *MagpieQueryView, queryFailure *FailureInfo, models *MagpieModelsView, modelsFailure *FailureInfo, blocked *FailureInfo) (SyncEntryView, SyncSourceView) {
	cfg := c.cfg.withDefaults()
	mode, modeLabel, targetText, keySource, keyConfigured, target, targetValid := syncModeSource(cfg, snapshot, resolved)
	addressValid := false
	if (mode == ConnectionModeInherited || mode == ConnectionModeTakeover) && targetValid {
		addressValid = validateCredentialTargetForMode(cfg, mode, target) == nil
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
	if queryReady {
		source.QueryAt = query.At
	}
	if modelsReady {
		source.ModelsAt = models.At
		source.ModelsCount = len(models.Models)
	}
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
		reason := "当前 Magpie 地址不能用于工具同步。"
		next := "请在 Magpie 页面修改服务根地址后重试。"
		if mode == ConnectionModeInherited {
			reason = "MAGPIE_BASE_URL 不能用于页面查询和工具同步。"
			next = "请部署者修改 MAGPIE_BASE_URL，或在 Magpie 页面保存连接后重试。"
		}
		info := magpieFailure(class, reason, next)
		failure = &info
	}
	if failure == nil && queryFailure != nil {
		copied := *queryFailure
		failure = &copied
	}
	if failure == nil && query == nil {
		info := magpieFailure("尚未查询", "尚未查询密钥，无法同步工具配置。", "请先在 Magpie 页面查询密钥。")
		failure = &info
	}
	if failure == nil && query.ReadOnly {
		info := magpieFailure("只读密钥", "当前密钥只读，不能用于同步工具配置。", "请更换为可写入的密钥并重新查询。")
		failure = &info
	}
	entry.Failure = failure
	entry.Blocked = failure != nil
	entry.Ready = failure == nil
	entry.GoSync = blocked == nil && resolveFailure == nil && addressValid && keyConfigured && !keyReadOnly && !syncScopeConfirmed(snapshot)
	return entry, source
}

func (c *RuntimeController) syncPageView(sessionID string) SyncPageView {
	view := SyncPageView{}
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
		view.Source = SyncSourceView{Mode: magpieModeOf(snapshot), ModeLabel: "状态存储只读", AddressValid: false}
		return view
	}
	resolved, resolveFailure := c.magpieResolveBinding(snapshot)
	query, queryFailure := c.magpieCachedQuery(resolved.Binding)
	models, modelsFailure := c.magpieCachedModels(resolved.Binding)
	entry, source := c.syncEntryAndSource(snapshot, resolved, resolveFailure, query, queryFailure, models, modelsFailure, blocked)
	view.Entry = entry
	view.Source = source
	view.ConfirmedScope = syncScopeFromState(snapshot.Sync)
	view.ScopeConfirmed = syncScopeConfirmed(snapshot)
	view.LastSync = syncLastSyncView(snapshot.LastSync)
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

func parseSyncSelection(rawTargets, rawContents []string, defaultModel string) (syncSelection, error) {
	if len(rawTargets) == 0 {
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
	if len(rawContents) == 0 {
		return syncSelection{}, errors.New("请至少选择一项同步内容。")
	}
	seenContents := make(map[string]bool)
	for _, content := range rawContents {
		switch content {
		case "models", "mcp":
			if seenContents[content] {
				return syncSelection{}, errors.New("同步内容选择重复。")
			}
			seenContents[content] = true
		default:
			return syncSelection{}, errors.New("同步内容选择无效。")
		}
	}
	selection := syncSelection{DefaultModel: strings.TrimSpace(defaultModel)}
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if seenTargets[tool] {
			selection.Targets = append(selection.Targets, tool)
		}
	}
	for _, content := range []string{"models", "mcp"} {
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
	return selection, nil
}

func syncSelectionFromPayload(payload syncTokenPayload) syncSelection {
	return syncSelection{
		Targets:       append([]string(nil), payload.Targets...),
		Contents:      append([]string(nil), payload.Contents...),
		DefaultModel:  payload.DefaultModel,
		ChangeDefault: payload.ChangeDefault,
	}
}

func syncSelectionView(selection syncSelection) SyncSelectionView {
	return SyncSelectionView{
		Targets:       append([]string(nil), selection.Targets...),
		Contents:      append([]string(nil), selection.Contents...),
		DefaultModel:  selection.DefaultModel,
		ChangeDefault: selection.ChangeDefault,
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

func parseSyncCount(raw string) (int, bool) {
	text := strings.TrimSpace(strings.ReplaceAll(raw, ",", ""))
	if text == "" || text == "未知" {
		return 0, false
	}
	value, err := strconv.Atoi(text)
	if err != nil {
		return 0, false
	}
	return value, true
}

func parseSyncModalities(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "未知" {
		return nil
	}
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == '、' || r == ',' || r == '，' })
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		switch part {
		case "文本":
			part = "text"
		case "图像":
			part = "image"
		case "音频":
			part = "audio"
		case "视频":
			part = "video"
		case "文件":
			part = "file"
		}
		out = append(out, part)
	}
	return out
}

func syncRenderModels(view *MagpieModelsView) []render.Model {
	if view == nil {
		return nil
	}
	models := make([]render.Model, 0, len(view.Models))
	for _, entry := range view.Models {
		model := render.Model{ID: entry.ID}
		if entry.Label != "" && entry.Label != "未知" {
			label := entry.Label
			model.DisplayName = &label
		}
		if value, ok := parseSyncCount(entry.Context); ok {
			context := value
			model.ContextWindow = &context
		}
		if value, ok := parseSyncCount(entry.MaxOutput); ok {
			maxTokens := value
			model.MaxTokens = &maxTokens
		}
		if inputs := parseSyncModalities(entry.Modalities); len(inputs) > 0 {
			model.Input = inputs
		}
		models = append(models, model)
	}
	return models
}

func syncModelSnapshotHash(models []render.Model) string {
	hash := sha256.New()
	for _, model := range models {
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
		Targets:         append([]string(nil), selection.Targets...),
		Contents:        append([]string(nil), selection.Contents...),
		DefaultModel:    selection.DefaultModel,
		ChangeDefault:   selection.ChangeDefault,
		Connection:      connection,
		ModelSnapshot:   modelHash,
		FileFingerprint: fileFingerprint,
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
		left.ModelSnapshot != right.ModelSnapshot || left.FileFingerprint != right.FileFingerprint ||
		!syncConnectionBindingsEqual(left.Connection, right.Connection) {
		return false
	}
	return true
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
	}
	for _, target := range plan.Targets {
		preview.TotalFiles += len(target.Files)
		preview.Changes += target.ChangedFiles
		if target.Blocked {
			preview.Blocked = true
		}
	}
	preview.HasChanges = preview.Changes > 0
	return preview
}
