package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type multicaPageData struct {
	View  MulticaPageView
	Shell ShellView
	CSRF  string
	Now   time.Time
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) requireSessionAPI(w http.ResponseWriter, r *http.Request) (sessionRecord, bool) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return sessionRecord{}, false
	}
	return session, true
}

func requireSessionCSRF(w http.ResponseWriter, r *http.Request, session sessionRecord) bool {
	if !secureEqual(session.csrfToken, r.Header.Get("X-CSRF-Token")) {
		writeJSONError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

func decodeRequestJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	body := http.MaxBytesReader(w, r.Body, 16*1024)
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return true
		}
		writeJSONError(w, http.StatusBadRequest, "bad request")
		return false
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "bad request")
		return false
	}
	return true
}

type confirmContext struct {
	Snapshot               State
	DaemonInstance         uint64
	DaemonRunning          bool
	DaemonRetained         bool
	DaemonRetainedInstance uint64
}

// captureConfirmContext reads the state snapshot and one daemon identity
// snapshot so a preview and its confirmation token describe the same scene,
// including a retained generation number.
func (s *Server) captureConfirmContext() (confirmContext, error) {
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		return confirmContext{}, err
	}
	daemon := s.runtime.daemon.confirmSnapshot()
	return confirmContext{
		Snapshot:               snapshot,
		DaemonInstance:         daemon.Instance,
		DaemonRunning:          daemon.Running,
		DaemonRetained:         daemon.Retained,
		DaemonRetainedInstance: daemon.RetainedInstance,
	}, nil
}

func (c confirmContext) binding(session sessionRecord, action, payload string) ConfirmBinding {
	mode := c.Snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	return ConfirmBinding{
		SessionID: session.id, Action: action, Payload: payload,
		Mode: mode, Revision: c.Snapshot.Revision,
		DaemonInstance:         c.DaemonInstance,
		DaemonRetained:         c.DaemonRetained,
		DaemonRetainedInstance: c.DaemonRetainedInstance,
	}
}

func workspaceConfirmPayload(workspace string) string {
	return "w=" + strings.TrimSpace(workspace)
}

func writeConfirmFailure(w http.ResponseWriter, result ConfirmConsumeResult) {
	if result == ConfirmStale {
		writeJSONError(w, http.StatusConflict, "连接或 daemon 状态已变化，请重新确认。")
		return
	}
	writeJSONError(w, http.StatusForbidden, "确认已失效，请重新发起并确认。")
}

func (s *Server) writeRuntimeMutationError(w http.ResponseWriter, err error) {
	if msg := runtimeBlockedMessage(err, s.runtime.lockErr); msg != "" {
		writeJSONError(w, http.StatusConflict, msg)
		return
	}
	if errors.Is(err, ErrOperationConflict) || errors.Is(err, ErrConnectionChanged) ||
		errors.Is(err, ErrRevisionChanged) || errors.Is(err, ErrWorkspaceDisabled) {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSONError(w, http.StatusBadRequest, err.Error())
}

func (s *Server) writeWriteStartFailure(w http.ResponseWriter, err error) {
	if msg := runtimeBlockedMessage(err, s.runtime.lockErr); msg != "" {
		writeJSONError(w, http.StatusConflict, msg)
		return
	}
	if errors.Is(err, ErrOperationConflict) || errors.Is(err, ErrConnectionChanged) || errors.Is(err, ErrRevisionChanged) {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSONError(w, http.StatusConflict, err.Error())
}

func (s *Server) handleMulticaPage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view := s.runtime.pageView()
	s.renderTemplate(w, http.StatusOK, s.multicaTmpl, multicaPageData{
		View:  view,
		Shell: s.shellForMultica(view),
		CSRF:  session.csrfToken,
		Now:   s.cfg.Now(),
	})
}

func (s *Server) handleMulticaAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSessionAPI(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleConnectionPreview(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Target string `json:"target"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "状态存储只读，无法保存连接。"})
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.previewSave(req.Target, &snapshot))
}

func (s *Server) handleConnectionSave(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Target string `json:"target"`
		PAT    string `json:"pat"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	if err := s.runtime.saveConnection(SaveConnectionInput{Target: req.Target, PAT: req.PAT}); err != nil {
		s.writeRuntimeMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleClearPreview(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	preview, err := s.runtime.clearPreview()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
	writeJSON(w, http.StatusOK, preview)
}

func (s *Server) handleClearConfirm(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		RemoveProfileLogin bool `json:"remove_profile_login"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
	preview, err := s.runtime.clearPreviewForSnapshot(ctx.Snapshot, ctx.DaemonRunning)
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
	if req.RemoveProfileLogin && !preview.ProfileMatchesWeb {
		writeJSONError(w, http.StatusBadRequest, "profile 登录与 Web 下发版本不一致，不能勾选同时删除 profile 登录。")
		return
	}
	binding := ctx.binding(session, "clear", fmt.Sprintf("r=%t", req.RemoveProfileLogin))
	token, err := s.confirm.Issue(binding)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": preview, "confirm_token": token})
}

func (s *Server) handleClear(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		ConfirmToken       string `json:"confirm_token"`
		RemoveProfileLogin bool   `json:"remove_profile_login"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
	payload := fmt.Sprintf("r=%t", req.RemoveProfileLogin)
	binding := ctx.binding(session, "clear", payload)
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	if err := s.runtime.clearCredentialsLocked(req.RemoveProfileLogin); err != nil {
		s.writeRuntimeMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleRestoreConfirm(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法恢复外部配置。")
		return
	}
	binding := ctx.binding(session, "restore", "")
	token, err := s.confirm.Issue(binding)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"confirm_token": token,
		"message":       "恢复外部配置将回到继承模式；旧入口需等 Web 管理服务停止并释放运行锁后恢复可用。Web 保存的连接记录会被移除。",
	})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request) {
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
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法恢复外部配置。")
		return
	}
	binding := ctx.binding(session, "restore", "")
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	if err := s.runtime.restoreExternalLocked(); err != nil {
		s.writeRuntimeMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleLoginConfirm(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		InterruptDaemon bool `json:"interrupt_daemon"`
		OnlyStep1       bool `json:"only_step1"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法登录。")
		return
	}
	preview, err := s.runtime.loginPreviewForSnapshot(ctx.Snapshot, ctx.DaemonRunning)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	payload := fmt.Sprintf("i=%t;s=%t", req.InterruptDaemon, req.OnlyStep1)
	binding := ctx.binding(session, "login", payload)
	token, err := s.confirm.Issue(binding)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"preview": preview, "confirm_token": token})
}

func (s *Server) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		ConfirmToken    string `json:"confirm_token"`
		InterruptDaemon bool   `json:"interrupt_daemon"`
		OnlyStep1       bool   `json:"only_step1"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	if strings.HasSuffix(r.URL.Path, "/retry/1") {
		req.OnlyStep1 = true
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	unlockOwned := true
	defer func() {
		if unlockOwned {
			release()
		}
	}()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法登录。")
		return
	}
	payload := fmt.Sprintf("i=%t;s=%t", req.InterruptDaemon, req.OnlyStep1)
	binding := ctx.binding(session, "login", payload)
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	op, err := s.runtime.ops.StartLoginOwned(session.id, req.InterruptDaemon, req.OnlyStep1, release)
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	unlockOwned = false
	writeJSON(w, http.StatusAccepted, map[string]any{"operation_id": op.ID, "operation": op})
}

func (s *Server) handleConfirmCancel(w http.ResponseWriter, r *http.Request) {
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
	status := "failed"
	cancelled := false
	expired := false
	switch result {
	case ConfirmCancelOK:
		status = "cancelled"
		cancelled = true
	case ConfirmCancelExpired:
		status = "expired"
		expired = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":    status,
		"cancelled": cancelled,
		"expired":   expired,
	})
}

func (s *Server) handleOperationGet(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	op, ok := s.runtime.ops.snapshotOperation(r.PathValue("id"), session.id)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, op)
}

func (s *Server) handleWorkspacesQuery(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	result := s.runtime.queryAndSelectWorkspacesLocked(true, nil)
	if result.Disabled {
		writeJSONError(w, http.StatusConflict, result.Message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"failure":        result.Failure,
		"message":        result.Message,
		"needs_reselect": result.NeedsReselect,
		"view":           s.runtime.pageView(),
	})
}

func (s *Server) handleWorkspacePreview(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Workspace string `json:"workspace"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法切换工作区。")
		return
	}
	preview, err := s.runtime.previewWorkspaceChangeForSnapshot(ctx.Snapshot, req.Workspace)
	if err != nil {
		if errors.Is(err, ErrWorkspaceDisabled) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	token, err := s.confirm.Issue(ctx.binding(session, "workspace_change", workspaceConfirmPayload(req.Workspace)))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		WorkspaceChangePreview
		ConfirmToken string `json:"confirm_token"`
	}{WorkspaceChangePreview: preview, ConfirmToken: token})
}

func (s *Server) handleWorkspaceChange(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Workspace    string `json:"workspace"`
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法切换工作区。")
		return
	}
	if ctx.Snapshot.Connections.Multica.Mode == ConnectionModeDisabled {
		writeJSONError(w, http.StatusConflict, ErrWorkspaceDisabled.Error())
		return
	}
	binding := ctx.binding(session, "workspace_change", workspaceConfirmPayload(req.Workspace))
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	if err := s.runtime.changeWorkspaceWithSnapshot(ctx.Snapshot, req.Workspace); err != nil {
		s.writeRuntimeMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleDeviceNamePreview(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法修改设备名称。")
		return
	}
	preview, err := s.runtime.previewDeviceNameChange(ctx.Snapshot, req.Name)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	restartRequired := ctx.DaemonRunning && s.runtime.daemon.NeedsStop()
	preview.RestartRequired = restartRequired
	impact := "保存后将在下次启动 daemon 时使用新的设备名称。"
	if restartRequired {
		impact = "保存后将重启 daemon 以应用新的设备名称，正在运行的任务可能中断。"
	}
	token, err := s.confirm.Issue(ctx.binding(session, "device_name_change", deviceNameConfirmPayload(preview.New)))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, struct {
		DeviceNamePreview
		ConfirmToken string `json:"confirm_token"`
		Impact       string `json:"impact"`
	}{DeviceNamePreview: preview, ConfirmToken: token, Impact: impact})
}

func (s *Server) handleDeviceNameSave(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Name         string `json:"name"`
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法修改设备名称。")
		return
	}
	preview, err := s.runtime.previewDeviceNameChange(ctx.Snapshot, req.Name)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	binding := ctx.binding(session, "device_name_change", deviceNameConfirmPayload(preview.New))
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	if err := s.runtime.persistDeviceName(ctx.Snapshot, preview.New); err != nil {
		if errors.Is(err, ErrRevisionChanged) {
			writeJSONError(w, http.StatusConflict, "连接或 daemon 状态已变化，请重新确认。")
			return
		}
		s.writeRuntimeMutationError(w, err)
		return
	}
	if err := s.runtime.applyDeviceName(preview.New); err != nil {
		info := s.daemonFailureFrom(err)
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":   "设备名称已保存，但 daemon 重启失败：" + info.Reason,
			"failure": info,
			"saved":   true,
		})
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) daemonFailureFrom(err error) FailureInfo {
	if last := s.runtime.daemon.StatusView().Failure; last != nil {
		return *last
	}
	if msg := runtimeBlockedMessage(err, s.runtime.lockErr); msg != "" {
		return FailureInfo{Class: FailureUnknown, Reason: msg, NextStep: "请根据运行状态说明处理后重试。"}
	}
	return FailureInfo{Class: FailureUnknown, Reason: err.Error(), NextStep: "请查看 daemon 状态后重试。"}
}

func (s *Server) handleDaemonStart(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	defer s.invalidateHarnessProbeCache()
	if err := s.runtime.startDaemonOwned(); err != nil {
		info := s.daemonFailureFrom(err)
		status := http.StatusConflict
		writeJSON(w, status, map[string]any{"error": info.Reason, "failure": info})
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleDaemonStopPrepare(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法停止 daemon。")
		return
	}
	impact := "仅停止当前管理服务自己启动的 daemon 子进程；正在运行的任务可能中断。"
	if !ctx.DaemonRunning {
		if ctx.DaemonRetained {
			impact = "daemon 主进程已退出，但进程组清理尚未确认；确认后将复核残留进程组，仍未确认时返回错误。"
		} else {
			impact = "daemon 当前未运行；确认后不会执行其他操作。"
		}
	}
	binding := ctx.binding(session, "daemon_stop", "")
	token, err := s.confirm.Issue(binding)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"confirm_token": token, "impact": impact})
}

func (s *Server) handleDaemonStop(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	defer s.invalidateHarnessProbeCache()
	var req struct {
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法停止 daemon。")
		return
	}
	binding := ctx.binding(session, "daemon_stop", "")
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	if err := s.runtime.stopDaemonOwnedLocked(); err != nil {
		writeJSONError(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleDaemonRestartPrepare(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法重启 daemon。")
		return
	}
	impact := "将停止当前管理服务自己启动的 daemon 子进程，然后使用当前登录重新启动；正在运行的任务可能中断。"
	if !ctx.DaemonRunning {
		impact = "daemon 当前未运行；确认后将直接使用当前登录启动 daemon。"
	}
	binding := ctx.binding(session, "daemon_restart", "")
	token, err := s.confirm.Issue(binding)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"confirm_token": token, "impact": impact})
}

func (s *Server) handleDaemonRestart(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	defer s.invalidateHarnessProbeCache()
	var req struct {
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	release, err := s.runtime.beginWrite()
	if err != nil {
		s.writeWriteStartFailure(w, err)
		return
	}
	defer release()
	ctx, err := s.captureConfirmContext()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法重启 daemon。")
		return
	}
	binding := ctx.binding(session, "daemon_restart", "")
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeConfirmFailure(w, result)
		return
	}
	if err := s.runtime.restartDaemonOwnedLocked(); err != nil {
		info := s.daemonFailureFrom(err)
		writeJSON(w, http.StatusConflict, map[string]any{"error": info.Reason, "failure": info})
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}

func (s *Server) handleCleanupRetry(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	if err := s.runtime.retryProfileCleanup(); err != nil {
		s.writeRuntimeMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.pageView())
}
