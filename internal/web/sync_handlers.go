package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

type syncPreparedPlan struct {
	Snapshot   State
	Resolved   magpieResolvedBinding
	Entry      SyncEntryView
	Source     SyncSourceView
	Plan       *render.SyncPlan
	Connection SyncConnectionBinding
	ModelHash  string
	Payload    syncTokenPayload
	BadRequest string
	Failure    *FailureInfo
}

func writeSyncFailure(w http.ResponseWriter, status int, failure *FailureInfo) {
	if failure == nil {
		writeJSONError(w, status, "同步工具配置不可用。")
		return
	}
	writeJSON(w, status, map[string]any{"error": failure.Reason, "failure": failure})
}

func (c *RuntimeController) syncRenderConfig(resolved magpieResolvedBinding) render.Config {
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
	codexHome := envValue("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	codexPath, _ := cfg.LookPath("codex")
	return render.Config{
		BaseURL:      DisplayMagpieTarget(resolved.Target),
		APIKey:       resolved.Key,
		DefaultModel: "",
		Home:         home,
		DshHome:      dshHome,
		CodexHome:    codexHome,
		Stdout:       cfg.Stdout,
		Stderr:       cfg.Stderr,
		CodexPath:    codexPath,
		Env:          cfg.Environ(),
		SkipClaude:   true,
		Context:      c.rootContext(),
		FileRename:   c.syncFileRename,
	}
}

func (c *RuntimeController) syncPreparePlan(snapshot State, selection syncSelection, blocked *FailureInfo) syncPreparedPlan {
	prepared := syncPreparedPlan{Snapshot: snapshot}
	resolved, resolveFailure := c.magpieResolveBinding(snapshot)
	prepared.Resolved = resolved
	query, queryFailure := c.magpieCachedQuery(resolved.Binding)
	modelsSnapshot := c.magpieModelsSnapshot(resolved.Binding)
	models, renderModels, modelsFailure := modelsSnapshot.View, modelsSnapshot.RenderModels, modelsSnapshot.Failure
	entry, source := c.syncEntryAndSource(snapshot, resolved, resolveFailure, query, queryFailure, models, renderModels, modelsFailure, blocked)
	prepared.Entry = entry
	prepared.Source = source
	if entry.Failure != nil {
		prepared.Failure = entry.Failure
		return prepared
	}
	planModels := []render.Model{}
	modelHash := ""
	if syncSelectionHas(selection.Contents, "models") {
		if modelsFailure != nil {
			copied := *modelsFailure
			copied.NextStep = "请稍后重试，系统会自动刷新模型目录；也可以只同步 MCP。"
			prepared.Failure = &copied
			return prepared
		}
		if modelsSnapshot.RenderModels == nil {
			info := magpieFailure("尚未刷新模型", "尚未刷新模型目录，无法写入模型配置。", "请稍后重试，系统会自动刷新模型目录。")
			prepared.Failure = &info
			return prepared
		}
		planModels = copyRenderModels(renderModels)
		modelHash = syncModelSnapshotHash(planModels)
	}
	if err := syncValidateDefaultModel(selection, planModels); err != nil {
		prepared.BadRequest = err.Error()
		return prepared
	}
	previousModels := copyRenderModels(snapshot.Sync.ModelsSnapshot)
	cfg := c.syncRenderConfig(resolved)
	scanOnly := len(selection.Targets) == 0 && syncSelectionMCPWork(snapshot, selection)
	planTargets := append([]string(nil), selection.Targets...)
	planContents := append([]string(nil), selection.Contents...)
	if scanOnly {
		// With no target tools selected, only scan previously confirmed target
		// files for explicit MCP cleanup. Saving the scope stays side-effect free.
		planTargets = append([]string(nil), snapshot.Sync.Targets...)
		planContents = []string{"mcp"}
	}
	input := render.PlanInput{
		Targets:            planTargets,
		Contents:           planContents,
		Models:             planModels,
		PreviousModels:     previousModels,
		OverwriteUnmanaged: selection.OverwriteUnmanaged,
		DefaultModel:       selection.DefaultModel,
		ChangeDefault:      selection.ChangeDefault,
	}
	if syncSelectionMCPWork(snapshot, selection) {
		selected := syncMCPServicesToRender(selection.MCPServices)
		if selected == nil {
			selected = []render.MCPServer{}
		}
		if scanOnly {
			selected = []render.MCPServer{}
		}
		input.MCPServers = selected
		prevServices, _, _, _ := syncMCPStatePrevious(snapshot)
		if len(prevServices) == 0 && len(snapshot.Sync.MCPServices) > 0 {
			prevServices = snapshot.Sync.MCPServices
		}
		input.MCPPreviousServers = syncMCPServicesToRender(prevServices)
		input.MCPManifest = append([]render.MCPOwnedEntry(nil), snapshot.Sync.MCPManifest...)
		input.MCPCleanup = append([]string(nil), selection.MCPCleanup...)
		if !syncSelectionHas(input.Contents, "mcp") {
			input.Contents = append(append([]string(nil), input.Contents...), "mcp")
		}
	}
	plan, err := render.Plan(cfg, input)
	if err != nil {
		info := magpieFailure("地址不可用", sanitizeSyncText(err.Error(), resolved.Key), "请检查 Magpie 服务根地址后重试。")
		prepared.Failure = &info
		return prepared
	}
	sanitizeSyncPlan(plan, resolved.Key)
	for index := range plan.Targets {
		target := &plan.Targets[index]
		if !isTaskTool(target.Tool) {
			continue
		}
		eval := c.evaluateToolKey(snapshot, resolved, nil, target.Tool)
		target.KeyStatus = eval.Status
	}
	plan.KeyStatus = ToolKeyStatusAvailable
	for _, target := range plan.Targets {
		if isTaskTool(target.Tool) && target.KeyStatus != ToolKeyStatusAvailable {
			plan.KeyStatus = ToolKeyStatusVerificationRequired
			break
		}
	}
	prepared.Plan = plan
	prepared.ModelHash = modelHash
	prepared.Connection = SyncConnectionBinding{
		Mode:              resolved.Mode,
		Target:            resolved.Target,
		CredentialVersion: resolved.Binding.CredentialVersion,
	}
	prepared.Payload = syncTokenPayloadFor(selection, prepared.Connection, modelHash, plan.FileFingerprint())
	return prepared
}

func (s *Server) handleSyncAPI(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.syncPageView(session.id))
}

func (s *Server) handleSyncPreview(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Targets            []string        `json:"targets"`
		Contents           []string        `json:"contents"`
		DefaultModel       string          `json:"default_model"`
		OverwriteUnmanaged bool            `json:"overwrite_unmanaged"`
		ConfirmToken       string          `json:"confirm_token"`
		MCPMode            string          `json:"mcp_mode"`
		MCPServices        json.RawMessage `json:"mcp_services"`
		MCPCleanup         []string        `json:"mcp_cleanup"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	mcpReq := syncMCPSelectionRequest{MCPMode: req.MCPMode, MCPServices: req.MCPServices, MCPCleanup: req.MCPCleanup}
	allowEmptyTargets := len(req.Targets) == 0 && mcpReq.hasNewRequest()
	allowEmptyContents := len(req.Contents) == 0 && mcpReq.hasNewRequest()
	selection, err := parseSyncSelectionWithOptions(req.Targets, req.Contents, req.DefaultModel, req.OverwriteUnmanaged, allowEmptyTargets, allowEmptyContents)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeSyncFailure(w, http.StatusConflict, syncBlockedFailure(blocked))
		return
	}
	s.runtime.magpieRenderMu.Lock()
	defer s.runtime.magpieRenderMu.Unlock()
	blocked := s.runtime.magpieOperationBlocked()
	if blocked != nil {
		writeSyncFailure(w, http.StatusConflict, syncBlockedFailure(blocked))
		return
	}
	if syncSelectionHas(selection.Contents, "models") {
		// Model previews always refresh /v1/models. A failed or invalid
		// response blocks confirmation instead of diffing stale models.
		if _, refreshFailure := s.runtime.magpieRefreshModels(); refreshFailure != nil {
			writeSyncFailure(w, http.StatusConflict, refreshFailure)
			return
		}
	}
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		info := magpieFailure("状态存储只读", "状态存储只读，无法读取同步所需状态。", "请从备份恢复状态后重启服务。")
		writeSyncFailure(w, http.StatusConflict, &info)
		return
	}
	if len(selection.Targets) == 0 && !syncStateHasConfirmedMCP(snapshot.Sync) && len(snapshot.Sync.MCPManifest) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请至少选择一个工具。")
		return
	}
	if len(selection.Contents) == 0 && !syncStateHasConfirmedMCP(snapshot.Sync) && len(req.MCPCleanup) == 0 {
		writeJSONError(w, http.StatusBadRequest, "请至少选择一项同步内容。")
		return
	}
	if mcpReq.hasNewRequest() {
		resolved, resolveFailure := s.runtime.magpieResolveBinding(snapshot)
		if resolveFailure == nil {
			if syncSelectionHas(selection.Contents, "mcp") {
				s.runtime.ensureSyncMCPCatalog(resolved)
			}
			if err := s.runtime.syncResolvePreviewMCP(snapshot, resolved, &selection, mcpReq); err != nil {
				var mcpErr *syncMCPResolveError
				if errors.As(err, &mcpErr) {
					writeSyncFailure(w, http.StatusConflict, &mcpErr.failure)
					return
				}
				writeJSONError(w, http.StatusBadRequest, err.Error())
				return
			}
		} else if err := s.runtime.syncResolvePreviewMCP(snapshot, resolved, &selection, mcpReq); err != nil {
			var mcpErr *syncMCPResolveError
			if errors.As(err, &mcpErr) {
				writeSyncFailure(w, http.StatusConflict, &mcpErr.failure)
				return
			}
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	prepared := s.runtime.syncPreparePlan(snapshot, selection, blocked)
	if prepared.BadRequest != "" {
		writeJSONError(w, http.StatusBadRequest, prepared.BadRequest)
		return
	}
	if prepared.Failure != nil {
		writeSyncFailure(w, http.StatusConflict, prepared.Failure)
		return
	}
	if invalid := syncValidateSelectedCleanup(prepared.Plan, selection.MCPCleanup); invalid != "" {
		writeJSONError(w, http.StatusBadRequest, invalid)
		return
	}
	preview := syncPreviewView(selection, prepared.Plan, prepared.Source)
	preview.ScopeChanged = syncSelectionScopeChanged(snapshot, selection)
	preview.Confirmable = preview.HasChanges || preview.RecheckRequired || preview.ScopeChanged
	preview.ScopeOnly = !preview.HasChanges && preview.ScopeChanged && !preview.Blocked
	response := SyncPreviewResponse{Preview: preview}
	confirmable := preview.Confirmable

	var oldPayload *syncTokenPayload
	if req.ConfirmToken != "" {
		binding, result := s.confirm.Peek(req.ConfirmToken, session.id, syncConfirmAction)
		if result != ConfirmOK {
			if result == ConfirmStale {
				writeJSONErrorCode(w, http.StatusConflict, syncCodeConfirmExpired, "确认已过期，请重新预览。")
				return
			}
			writeJSONErrorCode(w, http.StatusForbidden, syncCodeConfirmInvalid, "确认已失效，请重新预览。")
			return
		}
		decoded, decodeErr := decodeSyncTokenPayload(binding.Payload)
		if decodeErr != nil {
			writeJSONErrorCode(w, http.StatusForbidden, syncCodeConfirmInvalid, "确认已失效，请重新预览。")
			return
		}
		oldPayload = &decoded
	}
	if oldPayload != nil && syncTokenPayloadsEqual(*oldPayload, prepared.Payload) {
		// Rechecking unchanged content rotates the confirmation token: the old
		// token is canceled and the new one gets a full fresh TTL.
		s.confirm.Cancel(session.id, req.ConfirmToken)
		if confirmable {
			encoded, encodeErr := encodeSyncTokenPayload(prepared.Payload)
			if encodeErr != nil {
				writeJSONError(w, http.StatusInternalServerError, "internal error")
				return
			}
			token, issueErr := s.confirm.Issue(syncConfirmBinding(session.id, encoded))
			if issueErr != nil {
				writeJSONError(w, http.StatusInternalServerError, "internal error")
				return
			}
			response.ConfirmToken = token
		}
		response.Unchanged = true
		writeJSON(w, http.StatusOK, response)
		return
	}
	if oldPayload != nil {
		s.confirm.Cancel(session.id, req.ConfirmToken)
	}
	if confirmable {
		encoded, encodeErr := encodeSyncTokenPayload(prepared.Payload)
		if encodeErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal error")
			return
		}
		token, issueErr := s.confirm.Issue(syncConfirmBinding(session.id, encoded))
		if issueErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal error")
			return
		}
		response.ConfirmToken = token
	}
	if oldPayload != nil {
		response.Message = syncChangedText
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleSyncApply(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		ConfirmToken  string `json:"confirm_token"`
		ClaudeConsent bool   `json:"claude_consent"` // legacy field; Claude no longer needs separate consent
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	if req.ConfirmToken == "" {
		writeJSONErrorCode(w, http.StatusForbidden, syncCodeConfirmInvalid, "确认已失效，请重新预览。")
		return
	}
	if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
		writeSyncFailure(w, http.StatusConflict, syncBlockedFailure(blocked))
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		if errors.Is(err, ErrOperationConflict) {
			writeJSONErrorCode(w, http.StatusConflict, syncCodeOperationConflict, "另一个操作正在进行，请稍后重试。")
			return
		}
		if blocked := s.runtime.magpieOperationBlocked(); blocked != nil {
			writeSyncFailure(w, http.StatusConflict, syncBlockedFailure(blocked))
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
	s.runtime.magpieRenderMu.Lock()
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
	binding, result := s.confirm.Take(req.ConfirmToken, session.id, syncConfirmAction)
	if result != ConfirmOK {
		if result == ConfirmStale {
			writeJSONErrorCode(w, http.StatusConflict, syncCodeConfirmExpired, "确认已过期，请重新预览。")
			return
		}
		writeJSONErrorCode(w, http.StatusForbidden, syncCodeConfirmInvalid, "确认已失效，请重新预览。")
		return
	}
	payload, decodeErr := decodeSyncTokenPayload(binding.Payload)
	if decodeErr != nil {
		writeJSONErrorCode(w, http.StatusForbidden, syncCodeConfirmInvalid, "确认已失效，请重新预览。")
		return
	}
	payloadMCP := syncSelectionHasNewMCPFields(syncSelectionFromPayload(payload))
	if _, selectionErr := parseSyncSelectionWithOptions(payload.Targets, payload.Contents, payload.DefaultModel, payload.OverwriteUnmanaged, len(payload.Targets) == 0 && payloadMCP, len(payload.Contents) == 0 && payloadMCP); selectionErr != nil {
		writeJSONErrorCode(w, http.StatusConflict, syncCodeSyncChanged, "来源或文件有变化，请重新预览。")
		return
	}
	selection := syncSelectionFromPayload(payload)
	snapshot, snapshotErr := s.runtime.store.Snapshot()
	if snapshotErr != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法同步工具配置。")
		return
	}
	prepared := s.runtime.syncPreparePlan(snapshot, selection, nil)
	if prepared.BadRequest != "" || prepared.Failure != nil || !syncTokenPayloadsEqual(payload, prepared.Payload) {
		writeJSONErrorCode(w, http.StatusConflict, syncCodeSyncChanged, "来源或文件有变化，请重新预览。")
		return
	}
	now := s.cfg.Now().UTC().Format(time.RFC3339Nano)
	pending := syncPendingSummary(now, selection, prepared.Connection)
	if err := s.runtime.store.Update(func(state *State) error {
		state.Sync.Targets = append([]string(nil), selection.Targets...)
		state.Sync.Contents = append([]string(nil), selection.Contents...)
		state.Sync.ChangeDefault = selection.ChangeDefault
		if selection.ChangeDefault {
			state.Sync.DefaultModel = selection.DefaultModel
		} else {
			state.Sync.DefaultModel = ""
		}
		if syncSelectionHas(selection.Contents, "mcp") && !selection.MCPLegacy {
			state.Sync.MCPMode = selection.MCPMode
			state.Sync.MCPServices = copySyncMCPServices(selection.MCPServices)
		} else if !selection.MCPLegacy && syncSelectionHasNewMCPFields(selection) {
			// Stopping MCP sync/restore is an explicit scope change. Clear the
			// old dynamic selection so a later enable starts from defaults.
			state.Sync.MCPMode = ""
			state.Sync.MCPServices = nil
		}
		connection := prepared.Connection
		state.Sync.Connection = &connection
		state.Sync.ConfirmedAt = now
		state.Sync.ModelsSnapshot = prepared.Plan.SnapshotModels()
		if state.Sync.ToolBindings == nil {
			state.Sync.ToolBindings = make(map[string]ToolBinding)
		}
		for _, tool := range selection.Targets {
			if !isTaskTool(tool) {
				continue
			}
			state.Sync.ToolBindings[tool] = ToolBinding{
				Tool:              tool,
				Mode:              connection.Mode,
				Target:            connection.Target,
				CredentialVersion: connection.CredentialVersion,
				Verified:          false,
				VerifiedAt:        now,
				Reason:            "同步尚未完成，任务密钥已阻断；请等待同步结果或重新同步。",
			}
		}
		copied := copyResultSummary(*pending)
		state.LastSync = &copied
		return nil
	}); err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法同步工具配置。")
		return
	}
	op, opErr := s.runtime.ops.createSyncOperation(session.id, selection.Targets)
	if opErr != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	cfg := s.runtime.syncRenderConfig(prepared.Resolved)
	unlockRender := func() { s.runtime.magpieRenderMu.Unlock() }
	locksOwned = false
	renderOwned = false
	go s.runSyncOperation(op.ID, prepared.Plan, cfg, selection, prepared.Connection, release, unlockRender)
	writeJSON(w, http.StatusOK, map[string]any{"operation_id": op.ID, "operation": op})
}

func (m *OperationManager) createSyncOperation(sessionID string, targets []string) (*Operation, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	op, err := m.newOperationLocked("sync", sessionID)
	if err != nil {
		return nil, err
	}
	steps := make([]OperationStep, 0, len(targets))
	for index, tool := range targets {
		steps = append(steps, OperationStep{
			Step:   index + 1,
			Tool:   tool,
			Name:   syncToolDisplayName(tool),
			Status: "pending",
		})
	}
	op.Steps = steps
	m.latestSync[sessionID] = op.ID
	copied := *op
	copied.Steps = cloneOperationSteps(op.Steps)
	return &copied, nil
}

func (s *Server) updateSyncOperationProgress(opID string, event render.ApplyProgress) {
	s.runtime.ops.updateOperation(opID, func(op *Operation) {
		for index := range op.Steps {
			if op.Steps[index].Tool != event.Tool {
				continue
			}
			switch event.Phase {
			case "writing":
				op.Steps[index].Status = "writing"
				op.Steps[index].Detail = ""
			case "verifying":
				op.Steps[index].Status = "verifying"
				op.Steps[index].Detail = ""
			default:
				op.Steps[index].Status = event.Phase
				op.Steps[index].Detail = sanitizeSyncText(event.Reason, "")
			}
			op.Steps[index].At = s.cfg.Now().UTC().Format(time.RFC3339Nano)
		}
	})
}

func syncStepFailure(item SyncItemResult) *FailureInfo {
	if item.Reason == "" && item.Class == "" {
		return nil
	}
	class := item.Class
	if class == "" {
		class = syncResultLabel(item.Result)
	}
	reason := syncReasonDisplay(item)
	if reason == "" {
		reason = item.Reason
	}
	return &FailureInfo{Class: class, Reason: reason, NextStep: SyncResultNextStep(item)}
}

func (s *Server) runSyncOperation(opID string, plan *render.SyncPlan, cfg render.Config, selection syncSelection, binding SyncConnectionBinding, release, unlockRender func()) {
	defer release()
	defer unlockRender()
	defer func() {
		if recovered := recover(); recovered != nil {
			s.runtime.ops.updateOperation(opID, func(op *Operation) {
				op.Status = "failed"
				op.Message = "同步过程出现异常，结果待核实；请刷新结果。"
			})
		}
	}()
	applyResult := render.Apply(cfg, plan, render.ApplyOptions{
		Progress: func(event render.ApplyProgress) {
			s.updateSyncOperationProgress(opID, event)
		},
	})
	items := syncItemsFromApplyResult(applyResult, cfg.APIKey)
	syncAttachCleanupResults(&items, plan)
	nowTime := s.cfg.Now()
	now := nowTime.UTC().Format(time.RFC3339Nano)
	formatted := formatSyncTime(now, nowTime)
	verifyServers := syncSelectionVerifyMCPServers(selection)
	bindings := s.runtime.syncToolBindingsFromItems(cfg, binding, items, verifyServers, nowTime)
	summary := syncFinalSummary(items, now, selection, binding)
	home := cfg.Home
	if strings.TrimSpace(home) == "" {
		home = syncRuntimeHome(s.runtime.cfg)
	}
	markClaudeMCP := claudeMCPMarkerAfterApply(selection, plan, applyResult, home)
	claudeMCPBaseURL := normalizeClaudeMCPBaseURL(cfg.BaseURL)
	stateErr := s.runtime.store.Update(func(state *State) error {
		copied := copyResultSummary(*summary)
		state.LastSync = &copied
		applyToolBindings(state, bindings)
		state.Sync.MCPManifest = mergeSyncMCPManifest(state.Sync.MCPManifest, plan, items, selection)
		if markClaudeMCP && validateClaudeMCPBaseURL(claudeMCPBaseURL) == nil {
			state.Sync.ClaudeMCPSynced = true
			state.Sync.ClaudeMCPBaseURL = claudeMCPBaseURL
		}
		return nil
	})
	operationResult := &SyncOperationResult{
		Status:     summary.Status,
		Detail:     summary.Detail,
		At:         now,
		AtText:     formatted.Display,
		AtTitle:    formatted.Title,
		AtDatetime: formatted.Datetime,
		Targets:    cloneSyncItemResults(items),
	}
	itemByTool := make(map[string]SyncItemResult, len(items))
	for _, item := range items {
		itemByTool[item.Tool] = item
	}
	s.runtime.ops.updateOperation(opID, func(op *Operation) {
		for index := range op.Steps {
			item, ok := itemByTool[op.Steps[index].Tool]
			if !ok {
				continue
			}
			op.Steps[index].Status = item.Result
			op.Steps[index].Detail = item.Reason
			op.Steps[index].Failure = syncStepFailure(item)
			op.Steps[index].At = s.cfg.Now().UTC().Format(time.RFC3339Nano)
		}
		op.Result = operationResult
		op.Status = "done"
		op.Message = summary.Detail
		if stateErr != nil {
			op.Message = "同步已完成，但结果未能写入状态存储；请刷新后核实。"
		}
	})
	s.invalidateHarnessProbeCache()
}

func (s *Server) handleSyncOperationGet(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	op, ok := s.runtime.ops.snapshotOperation(r.PathValue("id"), session.id)
	if !ok || op.Kind != "sync" {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (s *Server) handleSyncConfirmCancel(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	result := s.confirm.Cancel(session.id, req.ConfirmToken)
	writeJSON(w, http.StatusOK, map[string]any{"cancelled": result == ConfirmCancelOK})
}

func (s *Server) handleSyncMCPRefresh(w http.ResponseWriter, r *http.Request) {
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
	scope, failure := s.runtime.refreshSyncMCPCatalog()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        failure == nil,
		"failure":   failure,
		"mcp_scope": scope,
	})
}
