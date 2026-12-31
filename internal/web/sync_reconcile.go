package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

const (
	SyncReconcileTriggerStartup     = "startup"
	SyncReconcileTriggerManualRetry = "manual_retry"

	SyncReconcileStatusRunning   = "running"
	SyncReconcileStatusOK        = "ok"
	SyncReconcileStatusUnchanged = "unchanged"
	SyncReconcileStatusPartial   = "partial"
	SyncReconcileStatusFailed    = "failed"
	SyncReconcileStatusSkipped   = "skipped"

	SyncReconcileActionRetry   = "retry"
	SyncReconcileActionPreview = "preview"

	syncReconcileConflictMessage = "另一个操作正在进行，请稍后重试。"
	syncReconcileNonTakeoverText = "仅接管模式自动核对"
	syncReconcileBindingChanged  = "连接已变更，请到配置同步页重新预览确认。"
	syncReconcileMissingSnapshot = "没有已保存的模型快照，请到配置同步页预览同步。"
)

type SyncReconcileView struct {
	At         string           `json:"at,omitempty"`
	AtText     string           `json:"at_text,omitempty"`
	AtTitle    string           `json:"at_title,omitempty"`
	AtDatetime string           `json:"at_datetime,omitempty"`
	Trigger    string           `json:"trigger,omitempty"`
	Status     string           `json:"status,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	NextStep   string           `json:"next_step,omitempty"`
	Action     string           `json:"action,omitempty"`
	Summary    string           `json:"summary,omitempty"`
	Items      []SyncItemResult `json:"items,omitempty"`
	Warnings   []string         `json:"warnings,omitempty"`
	Running    bool             `json:"running,omitempty"`
}

type SyncClaudeMCPView struct {
	Synced   bool   `json:"synced"`
	Lost     bool   `json:"lost"`
	Message  string `json:"message,omitempty"`
	NextStep string `json:"next_step,omitempty"`
	Action   string `json:"action,omitempty"`
}

func syncReconcileNow(c *RuntimeController) string {
	return c.cfg.Now().UTC().Format(time.RFC3339Nano)
}

func (c *RuntimeController) beginReconcileActive() bool {
	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()
	if c.reconcileActive {
		return false
	}
	c.reconcileActive = true
	return true
}

func (c *RuntimeController) endReconcileActive() {
	c.reconcileMu.Lock()
	c.reconcileActive = false
	c.reconcileMu.Unlock()
}

func (c *RuntimeController) reconcileIsActive() bool {
	c.reconcileMu.Lock()
	defer c.reconcileMu.Unlock()
	return c.reconcileActive
}

func (c *RuntimeController) storeReconcileRecord(record SyncReconcileRecord) error {
	copied := copySyncReconcileRecord(&record)
	canPersist := c.stateErr == nil && c.lockErr == nil && c.recoveryErr() == nil && !c.shutting.Load()
	if canPersist {
		paths := RuntimeContractForHome(c.cfg.Home)
		if _, exists, err := LoadRuntimeModePending(paths.Pending); err != nil || exists {
			canPersist = false
		}
	}
	if canPersist {
		if err := c.store.Update(func(state *State) error {
			state.Sync.LastReconcile = copySyncReconcileRecord(&record)
			return nil
		}); err == nil {
			c.reconcileMu.Lock()
			c.reconcileMemory = nil
			c.reconcileMu.Unlock()
			return nil
		}
	}
	c.reconcileMu.Lock()
	c.reconcileMemory = copied
	c.reconcileMu.Unlock()
	return errors.New("state read-only")
}

func reconcileRecordAfter(left, right *SyncReconcileRecord) bool {
	if left == nil {
		return false
	}
	if right == nil {
		return true
	}
	leftTime, leftErr := time.Parse(time.RFC3339Nano, left.At)
	rightTime, rightErr := time.Parse(time.RFC3339Nano, right.At)
	if leftErr != nil || rightErr != nil {
		return true
	}
	return !leftTime.Before(rightTime)
}

func (c *RuntimeController) currentReconcileRecord(snapshot State) *SyncReconcileRecord {
	c.reconcileMu.Lock()
	memory := copySyncReconcileRecord(c.reconcileMemory)
	c.reconcileMu.Unlock()
	var persisted *SyncReconcileRecord
	if snapshot.Sync.LastReconcile != nil {
		persisted = copySyncReconcileRecord(snapshot.Sync.LastReconcile)
	}
	if reconcileRecordAfter(memory, persisted) {
		return memory
	}
	return persisted
}

func syncReconcileRecordSummary(record SyncReconcileRecord) string {
	switch record.Status {
	case SyncReconcileStatusRunning:
		return "正在核对…"
	case SyncReconcileStatusSkipped:
		reason := strings.TrimSpace(record.Reason)
		if reason == "" {
			reason = "自动核对未执行"
		}
		if reason == syncReconcileNonTakeoverText {
			return reason
		}
		return "已跳过：" + reason
	case SyncReconcileStatusUnchanged:
		return "已完成，无需变更"
	case SyncReconcileStatusOK:
		parts := make([]string, 0, len(record.Items))
		for _, item := range record.Items {
			label := "已是最新"
			if item.Result == SyncResultWritten {
				label = "已补齐变更"
			}
			parts = append(parts, syncToolDisplayName(item.Tool)+" "+label)
		}
		if len(parts) == 0 {
			return "已完成"
		}
		return strings.Join(parts, "，")
	case SyncReconcileStatusPartial, SyncReconcileStatusFailed:
		parts := make([]string, 0, len(record.Items))
		for _, item := range record.Items {
			if item.Result == SyncResultWritten || item.Result == SyncResultUnchanged {
				continue
			}
			reason := syncReasonDisplay(item)
			if reason == "" {
				reason = syncResultLabel(item.Result)
			}
			if reason == "" {
				reason = item.Result
			}
			parts = append(parts, syncToolDisplayName(item.Tool)+" "+reason)
		}
		if len(parts) == 0 {
			if reason := strings.TrimSpace(record.Reason); reason != "" {
				return "未完成：" + reason
			}
			return "未完成"
		}
		return "未完成：" + strings.Join(parts, "；")
	default:
		if reason := strings.TrimSpace(record.Reason); reason != "" {
			return reason
		}
		return ""
	}
}

func syncReconcileRecordView(record SyncReconcileRecord, now time.Time) *SyncReconcileView {
	view := &SyncReconcileView{
		At:       record.At,
		Trigger:  record.Trigger,
		Status:   record.Status,
		Reason:   record.Reason,
		NextStep: record.NextStep,
		Action:   record.Action,
		Warnings: append([]string(nil), record.Warnings...),
		Running:  record.Status == SyncReconcileStatusRunning,
		Summary:  syncReconcileRecordSummary(record),
	}
	formatted := formatSyncTime(record.At, now)
	view.AtText = formatted.Display
	view.AtTitle = formatted.Title
	view.AtDatetime = formatted.Datetime
	items := cloneSyncItemResults(record.Items)
	for index := range items {
		fillSyncItemPresentation(&items[index])
	}
	view.Items = items
	if view.Warnings == nil {
		view.Warnings = nil
	}
	return view
}

func (c *RuntimeController) syncReconcileViewForSnapshot(snapshot State) *SyncReconcileView {
	if magpieModeOf(snapshot) != ConnectionModeTakeover {
		return &SyncReconcileView{
			Status:  SyncReconcileStatusSkipped,
			Reason:  syncReconcileNonTakeoverText,
			Summary: syncReconcileNonTakeoverText,
		}
	}
	record := c.currentReconcileRecord(snapshot)
	if record == nil {
		return &SyncReconcileView{
			Status:  SyncReconcileStatusRunning,
			Summary: "正在核对…",
			Running: true,
		}
	}
	return syncReconcileRecordView(*record, c.cfg.Now())
}

func (c *RuntimeController) syncReconcileUnavailableView(reason string) *SyncReconcileView {
	record := c.currentReconcileRecord(State{})
	if record != nil && record.Status != SyncReconcileStatusRunning {
		return syncReconcileRecordView(*record, c.cfg.Now())
	}
	if reason == "" {
		reason = "状态存储只读，无法读取同步状态。"
	}
	return &SyncReconcileView{
		Status:  SyncReconcileStatusSkipped,
		Reason:  reason,
		Summary: "已跳过：" + reason,
	}
}

func appendReconcileWarning(list *[]string, warning, key string) {
	warning = sanitizeSyncText(strings.TrimSpace(warning), key)
	if warning == "" {
		return
	}
	for _, existing := range *list {
		if existing == warning {
			return
		}
	}
	*list = append(*list, warning)
}

func joinUniqueTexts(values []string) string {
	seen := make(map[string]bool)
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
	}
	return strings.Join(out, "；")
}

func syncReconcileFailureParts(items []SyncItemResult) []string {
	parts := make([]string, 0, len(items))
	for _, item := range items {
		if item.Result == SyncResultWritten || item.Result == SyncResultUnchanged {
			continue
		}
		reason := syncReasonDisplay(item)
		if reason == "" {
			reason = syncResultLabel(item.Result)
		}
		if reason == "" {
			reason = item.Result
		}
		parts = append(parts, syncToolDisplayName(item.Tool)+" "+reason)
	}
	return parts
}

func syncReconcileTerminalRecord(trigger, at string, items []SyncItemResult, warnings []string) SyncReconcileRecord {
	record := SyncReconcileRecord{
		At:       at,
		Trigger:  trigger,
		Items:    cloneSyncItemResults(items),
		Warnings: append([]string(nil), warnings...),
	}
	successes := 0
	failures := 0
	written := 0
	hasBlocked := false
	hasRestoreFailed := false
	nextSteps := make([]string, 0, len(items))
	for _, item := range items {
		switch item.Result {
		case SyncResultWritten:
			successes++
			written++
		case SyncResultUnchanged:
			successes++
		default:
			failures++
			if item.Result == SyncResultBlocked {
				hasBlocked = true
			}
			if item.Result == SyncResultRestoreFailed {
				hasRestoreFailed = true
			}
			nextSteps = append(nextSteps, SyncResultNextStep(item))
		}
	}
	switch {
	case failures == 0 && written > 0:
		record.Status = SyncReconcileStatusOK
	case failures == 0:
		record.Status = SyncReconcileStatusUnchanged
	case successes > 0:
		record.Status = SyncReconcileStatusPartial
	default:
		record.Status = SyncReconcileStatusFailed
	}
	if failures > 0 {
		parts := syncReconcileFailureParts(items)
		if len(parts) > 0 {
			record.Reason = strings.Join(parts, "；")
		}
		switch {
		case hasRestoreFailed:
			record.Action = ""
			record.NextStep = joinUniqueTexts(nextSteps)
			if record.NextStep == "" {
				record.NextStep = "请根据恢复失败的文件路径手动恢复原文件。"
			}
		case hasBlocked:
			record.Action = SyncReconcileActionPreview
			record.NextStep = joinUniqueTexts(nextSteps)
			if record.NextStep == "" {
				record.NextStep = "请到配置同步页重新预览确认。"
			}
		default:
			record.Action = SyncReconcileActionRetry
			record.NextStep = joinUniqueTexts(nextSteps)
			if record.NextStep == "" {
				record.NextStep = "请检查目录权限、磁盘空间或文件占用情况后重试。"
			}
		}
	}
	return record
}

func (c *RuntimeController) recordReconcileSkip(trigger, reason, next, action string, warnings []string) {
	reason = strings.TrimSpace(reason)
	next = strings.TrimSpace(next)
	record := SyncReconcileRecord{
		At:       syncReconcileNow(c),
		Trigger:  trigger,
		Status:   SyncReconcileStatusSkipped,
		Reason:   reason,
		NextStep: next,
		Action:   action,
		Warnings: append([]string(nil), warnings...),
	}
	_ = c.storeReconcileRecord(record)
}

type reconcilePrecheck struct {
	skip   bool
	reason string
	next   string
	action string
}

// reconcileBlockedPrecheck mirrors magpieOperationBlocked/magpieGoSync for the
// restart path while distinguishing state-read-only and lock-busy skips.
func (c *RuntimeController) reconcileBlockedPrecheck(snapshot State) reconcilePrecheck {
	if c.stateErr != nil {
		return reconcilePrecheck{skip: true, reason: "状态存储只读，无法自动核对工具配置。", next: "请从备份恢复状态后重启服务。"}
	}
	if err := c.recoveryErr(); err != nil {
		if blocked := syncBlockedFailure(c.magpieOperationBlocked()); blocked != nil {
			return reconcilePrecheck{skip: true, reason: blocked.Reason, next: blocked.NextStep}
		}
		return reconcilePrecheck{skip: true, reason: "运行状态需要人工恢复，未自动核对工具配置。", next: "请按页面提示修复后重启服务。"}
	}
	paths := RuntimeContractForHome(c.cfg.Home)
	if _, exists, err := LoadRuntimeModePending(paths.Pending); err != nil || exists {
		return reconcilePrecheck{skip: true, reason: "模式切换尚未完成，未自动核对工具配置。", next: "请刷新页面；若仍存在，请重启管理服务完成恢复。"}
	}
	if c.lockErr != nil {
		action := ""
		if errors.Is(c.lockErr, ErrRuntimeLockBusy) {
			action = SyncReconcileActionRetry
		}
		if blocked := syncBlockedFailure(c.magpieOperationBlocked()); blocked != nil {
			return reconcilePrecheck{skip: true, reason: blocked.Reason, next: blocked.NextStep, action: action}
		}
		if errors.Is(c.lockErr, ErrRuntimeLockBusy) {
			return reconcilePrecheck{skip: true, reason: "另一个入口持有运行锁，当前不能同步工具配置。", next: "请等待另一个入口结束后重启服务。", action: action}
		}
		return reconcilePrecheck{skip: true, reason: "运行锁不可用，未自动核对工具配置。", next: "请检查运行目录与权限后重启服务。"}
	}
	if blocked := c.magpieOperationBlocked(); blocked != nil {
		converted := syncBlockedFailure(blocked)
		action := ""
		if converted.Class == "运行锁占用" {
			action = SyncReconcileActionRetry
		}
		return reconcilePrecheck{skip: true, reason: converted.Reason, next: converted.NextStep, action: action}
	}
	_ = snapshot
	return reconcilePrecheck{}
}

// startupSyncReconcile runs one offline restart reconciliation pass. The
// caller may launch it in a goroutine; it holds the same opMu ->
// magpieRenderMu lock order as page sync writes and releases both on every
// path including panics.
func (c *RuntimeController) startupSyncReconcile() {
	if c.shutting.Load() {
		return
	}
	ctx := c.rootContext()
	if ctx != nil && ctx.Err() != nil {
		return
	}
	c.reconcileRun(ctx, SyncReconcileTriggerStartup)
}

func (c *RuntimeController) reconcileRun(ctx context.Context, trigger string) {
	if c.stateErr != nil {
		c.recordReconcileSkip(trigger, "状态存储只读，无法自动核对工具配置。", "请从备份恢复状态后重启服务。", "", nil)
		return
	}
	snapshot, err := c.store.Snapshot()
	if err != nil {
		c.recordReconcileSkip(trigger, "状态存储只读，无法读取自动核对所需状态。", "请从备份恢复状态后重启服务。", "", nil)
		return
	}
	if magpieModeOf(snapshot) != ConnectionModeTakeover {
		return
	}
	if check := c.reconcileBlockedPrecheck(snapshot); check.skip {
		c.recordReconcileSkip(trigger, check.reason, check.next, check.action, nil)
		return
	}
	release, err := c.beginWrite()
	if err != nil {
		if errors.Is(err, ErrOperationConflict) {
			c.recordReconcileSkip(trigger, syncReconcileConflictMessage, "请等待当前操作结束后重试。", SyncReconcileActionRetry, nil)
			return
		}
		if blocked := syncBlockedFailure(c.magpieOperationBlocked()); blocked != nil {
			action := ""
			if blocked.Class == "运行锁占用" {
				action = SyncReconcileActionRetry
			}
			c.recordReconcileSkip(trigger, blocked.Reason, blocked.NextStep, action, nil)
			return
		}
		c.recordReconcileSkip(trigger, sanitizeSyncText(err.Error(), ""), "请检查运行状态后重试。", SyncReconcileActionRetry, nil)
		return
	}
	if !c.magpieRenderMu.TryLock() {
		release()
		c.recordReconcileSkip(trigger, syncReconcileConflictMessage, "请等待当前操作结束后重试。", SyncReconcileActionRetry, nil)
		return
	}
	c.reconcileWithLocks(ctx, trigger, true, release, c.magpieRenderMu.Unlock)
}

// reconcileWithLocks takes ownership of both locks and releases them on return
// or panic. When writeRunning is set the caller is startup: it records the
// running pass only after rechecking takeover mode and write blockers.
func (c *RuntimeController) reconcileWithLocks(ctx context.Context, trigger string, writeRunning bool, release, unlockRender func()) {
	if !c.beginReconcileActive() {
		unlockRender()
		release()
		return
	}
	defer release()
	defer unlockRender()
	defer c.endReconcileActive()
	defer func() {
		if recovered := recover(); recovered != nil {
			record := SyncReconcileRecord{
				At:       syncReconcileNow(c),
				Trigger:  trigger,
				Status:   SyncReconcileStatusFailed,
				Reason:   "自动核对过程出现异常。",
				NextStep: "请点击「重试核对」或到配置同步页重新预览确认。",
				Action:   SyncReconcileActionRetry,
			}
			_ = c.storeReconcileRecord(record)
		}
	}()
	if writeRunning {
		snapshot, err := c.store.Snapshot()
		if err != nil || c.stateErr != nil {
			c.recordReconcileSkip(trigger, "状态存储只读，无法保存自动核对结果。", "请从备份恢复状态后重启服务。", "", nil)
			return
		}
		if magpieModeOf(snapshot) != ConnectionModeTakeover {
			return
		}
		if check := c.reconcileBlockedPrecheck(snapshot); check.skip {
			c.recordReconcileSkip(trigger, check.reason, check.next, check.action, nil)
			return
		}
		running := SyncReconcileRecord{
			At:      syncReconcileNow(c),
			Trigger: trigger,
			Status:  SyncReconcileStatusRunning,
		}
		if err := c.storeReconcileRecord(running); err != nil {
			c.recordReconcileSkip(trigger, "状态存储只读，无法保存自动核对结果。", "请从备份恢复状态后重启服务。", "", nil)
			return
		}
	}
	c.reconcileEvaluate(ctx, trigger)
}

func (c *RuntimeController) reconcileEvaluate(ctx context.Context, trigger string) {
	snapshot, err := c.store.Snapshot()
	if err != nil || c.stateErr != nil {
		c.recordReconcileSkip(trigger, "状态存储只读，无法读取自动核对所需状态。", "请从备份恢复状态后重启服务。", "", nil)
		return
	}
	if check := c.reconcileBlockedPrecheck(snapshot); check.skip {
		c.recordReconcileSkip(trigger, check.reason, check.next, check.action, nil)
		return
	}
	if magpieModeOf(snapshot) != ConnectionModeTakeover {
		c.recordReconcileSkip(trigger, syncReconcileNonTakeoverText, "仅接管模式会自动核对工具配置。", "", nil)
		return
	}
	selection := syncSelection{
		Contents:      append([]string(nil), snapshot.Sync.Contents...),
		DefaultModel:  snapshot.Sync.DefaultModel,
		ChangeDefault: snapshot.Sync.ChangeDefault,
	}
	reconcileMCP, reconcilePrevMCP, reconcileManifest, reconcileMCPLegacy, _ := syncReconcileMCPInput(snapshot)
	selection.MCPLegacy = reconcileMCPLegacy
	selection.MCPMode = snapshot.Sync.MCPMode
	selection.MCPServices = copySyncMCPServices(snapshot.Sync.MCPServices)
	if !syncScopeConfirmedState(snapshot.Sync) {
		c.recordReconcileSkip(trigger, "尚未确认配置同步范围，请到配置同步页预览同步。", "请在配置同步页选择工具和内容并预览确认。", SyncReconcileActionPreview, nil)
		return
	}
	resolved, resolveFailure := c.magpieResolveBinding(snapshot)
	if resolveFailure != nil {
		reason := sanitizeSyncText(resolveFailure.Reason, "")
		next := sanitizeSyncText(resolveFailure.NextStep, "")
		c.recordReconcileSkip(trigger, reason, next, "", nil)
		return
	}
	effective := SyncConnectionBinding{
		Mode:              resolved.Mode,
		Target:            resolved.Target,
		CredentialVersion: resolved.Binding.CredentialVersion,
	}
	if snapshot.Sync.Connection == nil || !syncConnectionBindingsEqual(*snapshot.Sync.Connection, effective) {
		c.recordReconcileSkip(trigger, syncReconcileBindingChanged, "请到配置同步页重新预览并确认。", SyncReconcileActionPreview, nil)
		return
	}
	for _, tool := range []string{"dsh", "codex"} {
		if syncSelectionHas(snapshot.Sync.Targets, tool) {
			selection.Targets = append(selection.Targets, tool)
		}
	}
	if len(selection.Targets) == 0 {
		c.recordReconcileSkip(trigger, "当前同步范围没有可自动核对的工具（DSH、Codex）。", "请到配置同步页重新选择 DSH 或 Codex 并预览确认。", SyncReconcileActionPreview, nil)
		return
	}
	hasModels := syncSelectionHas(selection.Contents, "models")
	if hasModels && snapshot.Sync.ModelsSnapshot == nil {
		c.recordReconcileSkip(trigger, syncReconcileMissingSnapshot, "请在配置同步页重新预览确认（系统会自动刷新模型目录）。", SyncReconcileActionPreview, nil)
		return
	}
	models := copyRenderModels(snapshot.Sync.ModelsSnapshot)
	warnings := []string{}
	if selection.ChangeDefault && selection.DefaultModel != "" {
		found := false
		for _, model := range models {
			if model.ID == selection.DefaultModel {
				found = true
				break
			}
		}
		if !found {
			appendReconcileWarning(&warnings, fmt.Sprintf("默认模型 %s 不在已保存模型快照中，本次未切换默认模型。", selection.DefaultModel), resolved.Key)
			selection.ChangeDefault = false
		}
	}
	if selection.ChangeDefault && selection.DefaultModel == "" {
		selection.ChangeDefault = false
	}
	if err := validateCredentialTargetLocally(c.cfg, resolved.Mode, resolved.Target); err != nil {
		reason := sanitizeSyncText(err.Error(), resolved.Key)
		next := "请修正 Magpie 服务根地址后重新预览确认。"
		if isLoopbackTargetHost(resolved.Target.Host) {
			if !strings.Contains(reason, "改用可经代理访问的地址") {
				reason = "当前 Magpie 地址是回环或未指定地址，无法自动核对工具配置。"
			}
			next = "请部署者改用可经代理访问的地址后重新预览确认。"
		}
		c.recordReconcileSkip(trigger, reason, next, SyncReconcileActionPreview, warnings)
		return
	}
	// Read-only container MCP check runs on the startup path too. It never
	// writes ~/.claude.json and never clears the persisted marker.
	_ = c.syncClaudeMCPView(snapshot)

	cfg := c.syncRenderConfig(resolved)
	if ctx != nil {
		cfg.Context = ctx
	}
	cancelled := func() bool {
		if c.shutting.Load() {
			return true
		}
		return ctx != nil && ctx.Err() != nil
	}
	items := make([]SyncItemResult, 0, len(selection.Targets))
	bindings := make(map[string]ToolBinding)
	nowTime := c.cfg.Now()
	for index, tool := range selection.Targets {
		if cancelled() {
			for _, remaining := range selection.Targets[index:] {
				item := SyncItemResult{
					Tool:     remaining,
					Result:   SyncResultUnwritten,
					Reason:   "服务正在停止，未完成自动核对。",
					NextStep: "请等待服务启动后重试核对。",
				}
				if isTaskTool(remaining) {
					item.KeyStatus = ToolKeyStatusBlocked
					item.KeyDetail = "自动核对未完成，任务密钥已阻断；请重新同步工具配置。"
					bindings[remaining] = ToolBinding{
						Tool:              remaining,
						Mode:              effective.Mode,
						Target:            effective.Target,
						CredentialVersion: effective.CredentialVersion,
						Verified:          false,
						VerifiedAt:        nowTime.UTC().Format(time.RFC3339Nano),
						Reason:            item.KeyDetail,
					}
				}
				fillSyncItemPresentation(&item)
				items = append(items, item)
			}
			break
		}
		input := render.PlanInput{
			Targets:            []string{tool},
			Contents:           append([]string(nil), selection.Contents...),
			Models:             copyRenderModels(models),
			PreviousModels:     copyRenderModels(models),
			DefaultModel:       selection.DefaultModel,
			ChangeDefault:      selection.ChangeDefault,
			MCPServers:         reconcileMCP,
			MCPPreviousServers: reconcilePrevMCP,
			MCPManifest:        reconcileManifest,
		}
		plan, planErr := render.Plan(cfg, input)
		if planErr != nil {
			item := SyncItemResult{
				Tool:   tool,
				Result: SyncResultUnwritten,
				Class:  "地址不可用",
				Reason: sanitizeSyncText(planErr.Error(), resolved.Key),
			}
			if isTaskTool(tool) {
				item.KeyStatus = ToolKeyStatusBlocked
				item.KeyDetail = "地址不可用，自动核对未完成，任务密钥已阻断。"
				bindings[tool] = ToolBinding{
					Tool:              tool,
					Mode:              effective.Mode,
					Target:            effective.Target,
					CredentialVersion: effective.CredentialVersion,
					Verified:          false,
					VerifiedAt:        nowTime.UTC().Format(time.RFC3339Nano),
					Reason:            item.KeyDetail,
				}
			}
			fillSyncItemPresentation(&item)
			items = append(items, item)
			appendReconcileWarning(&warnings, syncKeyStatusHintIfNeeded(tool, item.KeyStatus), resolved.Key)
			continue
		}
		sanitizeSyncPlan(plan, resolved.Key)
		for _, warning := range plan.Warnings {
			appendReconcileWarning(&warnings, warning, resolved.Key)
		}
		var targetPlan *render.TargetPlan
		for targetIndex := range plan.Targets {
			if plan.Targets[targetIndex].Tool == tool {
				targetPlan = &plan.Targets[targetIndex]
				break
			}
		}
		var toolItems []SyncItemResult
		if targetPlan == nil {
			item := SyncItemResult{Tool: tool, Result: SyncResultUnchanged, KeyStatus: plan.KeyStatus}
			fillSyncItemPresentation(&item)
			toolItems = []SyncItemResult{item}
		} else if targetPlan.Blocked || targetPlan.ChangedFiles > 0 {
			applyResult := render.Apply(cfg, plan, render.ApplyOptions{SkipClaude: true})
			for _, warning := range applyResult.Warnings {
				appendReconcileWarning(&warnings, warning, resolved.Key)
			}
			toolItems = syncItemsFromApplyResult(applyResult, resolved.Key)
			if len(toolItems) == 0 {
				item := SyncItemResult{Tool: tool, Result: SyncResultUnwritten, Class: "无法写入", Reason: "没有收到写入结果。", KeyStatus: targetPlan.KeyStatus}
				fillSyncItemPresentation(&item)
				toolItems = []SyncItemResult{item}
			}
		} else {
			item := SyncItemResult{Tool: tool, Result: SyncResultUnchanged, KeyStatus: targetPlan.KeyStatus}
			fillSyncItemPresentation(&item)
			toolItems = []SyncItemResult{item}
		}
		if isTaskTool(tool) {
			toolBindings := c.syncToolBindingsFromItems(cfg, effective, toolItems, syncSelectionVerifyMCPServersFromState(snapshot), nowTime)
			for key, value := range toolBindings {
				bindings[key] = value
			}
		}
		if selection.MCPMode != "" && syncSelectionHas(selection.Contents, "mcp") {
			reconcileManifest = mergeSyncMCPManifestForTool(reconcileManifest, plan, toolItems, selection, tool)
		}
		items = append(items, toolItems...)
		for _, item := range toolItems {
			if hint := syncKeyStatusHintIfNeeded(item.Tool, item.KeyStatus); hint != "" {
				appendReconcileWarning(&warnings, hint, resolved.Key)
			}
		}
	}
	if len(bindings) > 0 || snapshot.Sync.MCPMode != "" {
		if err := c.store.Update(func(state *State) error {
			applyToolBindings(state, bindings)
			if snapshot.Sync.MCPMode != "" && syncSelectionHas(snapshot.Sync.Contents, "mcp") {
				state.Sync.MCPManifest = reconcileManifest
			}
			return nil
		}); err != nil {
			appendReconcileWarning(&warnings, "自动核对结果未能写入任务密钥绑定。", resolved.Key)
		}
	}
	record := syncReconcileTerminalRecord(trigger, syncReconcileNow(c), items, warnings)
	_ = c.storeReconcileRecord(record)
}

func syncKeyStatusHintIfNeeded(tool, status string) string {
	if !isTaskTool(tool) {
		return ""
	}
	if status != ToolKeyStatusAvailable && status != "" {
		return syncKeyStatusHint(status)
	}
	return ""
}

func (s *Server) handleSyncReconcileRetry(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct{}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	if s.runtime.reconcileIsActive() {
		writeJSONErrorCode(w, http.StatusConflict, syncCodeOperationConflict, syncReconcileConflictMessage)
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		if errors.Is(err, ErrOperationConflict) {
			writeJSONErrorCode(w, http.StatusConflict, syncCodeOperationConflict, syncReconcileConflictMessage)
			return
		}
		if blocked := syncBlockedFailure(s.runtime.magpieOperationBlocked()); blocked != nil {
			writeSyncFailure(w, http.StatusConflict, blocked)
			return
		}
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	locksOwned := true
	defer func() {
		if locksOwned {
			release()
		}
	}()
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeSyncFailure(w, http.StatusConflict, syncBlockedFailure(blocked))
		return
	}
	if !s.runtime.magpieRenderMu.TryLock() {
		writeJSONErrorCode(w, http.StatusConflict, syncCodeOperationConflict, syncReconcileConflictMessage)
		return
	}
	renderOwned := true
	defer func() {
		if renderOwned {
			s.runtime.magpieRenderMu.Unlock()
		}
	}()
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeSyncFailure(w, http.StatusConflict, syncBlockedFailure(blocked))
		return
	}
	if s.runtime.reconcileIsActive() {
		writeJSONErrorCode(w, http.StatusConflict, syncCodeOperationConflict, syncReconcileConflictMessage)
		return
	}
	trigger := SyncReconcileTriggerManualRetry
	running := SyncReconcileRecord{
		At:      syncReconcileNow(s.runtime),
		Trigger: trigger,
		Status:  SyncReconcileStatusRunning,
	}
	if err := s.runtime.storeReconcileRecord(running); err != nil {
		if blocked := syncBlockedFailure(s.runtime.magpieOperationBlocked()); blocked != nil {
			writeSyncFailure(w, http.StatusConflict, blocked)
			return
		}
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法保存自动核对结果。")
		return
	}
	unlockRender := s.runtime.magpieRenderMu.Unlock
	locksOwned = false
	renderOwned = false
	go s.runtime.reconcileWithLocks(s.runtime.rootContext(), trigger, false, release, unlockRender)
	response := map[string]any{"status": SyncReconcileStatusRunning}
	if snapshot, snapErr := s.runtime.store.Snapshot(); snapErr == nil {
		response["reconcile"] = s.runtime.syncReconcileViewForSnapshot(snapshot)
	}
	writeJSON(w, http.StatusOK, response)
}
