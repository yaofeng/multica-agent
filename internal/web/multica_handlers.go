package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type multicaPageData struct {
	View MulticaPageView
	CSRF string
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func (s *Server) requireSessionAPI(w http.ResponseWriter, r *http.Request) (sessionRecord, bool) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if _, err := r.Cookie(sessionCookieName); err == nil {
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

func (s *Server) currentConfirmBinding(session sessionRecord, action, payload string) (ConfirmBinding, error) {
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		return ConfirmBinding{}, err
	}
	mode := snapshot.Connections.Multica.Mode
	if mode == "" {
		mode = ConnectionModeInherited
	}
	return ConfirmBinding{
		SessionID: session.id, Action: action, Payload: payload,
		Mode: mode, Revision: snapshot.Revision,
		DaemonInstance: s.runtime.daemon.Instance(),
	}, nil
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
		if _, err := r.Cookie(sessionCookieName); err == nil {
			s.clearCookie(w, sessionCookieName)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.renderTemplate(w, http.StatusOK, s.multicaTmpl, multicaPageData{
		View: s.runtime.pageView(),
		CSRF: session.csrfToken,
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
	preview, err := s.runtime.clearPreview()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
	if req.RemoveProfileLogin && !preview.ProfileMatchesWeb {
		writeJSONError(w, http.StatusBadRequest, "profile 登录与 Web 下发版本不一致，不能勾选同时删除 profile 登录。")
		return
	}
	binding, err := s.currentConfirmBinding(session, "clear", fmt.Sprintf("r=%t", req.RemoveProfileLogin))
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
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
	payload := fmt.Sprintf("r=%t", req.RemoveProfileLogin)
	binding, err := s.currentConfirmBinding(session, "clear", payload)
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除凭据。")
		return
	}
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
	binding, err := s.currentConfirmBinding(session, "restore", "")
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法恢复外部配置。")
		return
	}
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
	binding, err := s.currentConfirmBinding(session, "restore", "")
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法恢复外部配置。")
		return
	}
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
	preview, err := s.runtime.loginPreview()
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	payload := fmt.Sprintf("i=%t;s=%t", req.InterruptDaemon, req.OnlyStep1)
	binding, err := s.currentConfirmBinding(session, "login", payload)
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法登录。")
		return
	}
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
	payload := fmt.Sprintf("i=%t;s=%t", req.InterruptDaemon, req.OnlyStep1)
	binding, err := s.currentConfirmBinding(session, "login", payload)
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法登录。")
		return
	}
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
	s.confirm.Cancel(session.id, req.ConfirmToken)
	writeJSON(w, http.StatusOK, map[string]bool{"cancelled": true})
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
	preview, err := s.runtime.previewWorkspaceChange(req.Workspace)
	if err != nil {
		if errors.Is(err, ErrWorkspaceDisabled) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, preview)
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
		Workspace string `json:"workspace"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	if err := s.runtime.changeWorkspace(req.Workspace); err != nil {
		s.writeRuntimeMutationError(w, err)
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
	impact := "仅停止当前管理服务自己启动的 daemon 子进程；正在运行的任务可能中断。"
	if !s.runtime.daemon.Running() {
		impact = "daemon 当前未运行；确认后不会执行其他操作。"
	}
	binding, err := s.currentConfirmBinding(session, "daemon_stop", "")
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法停止 daemon。")
		return
	}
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
	binding, err := s.currentConfirmBinding(session, "daemon_stop", "")
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法停止 daemon。")
		return
	}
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
	impact := "将停止当前管理服务自己启动的 daemon 子进程，然后使用当前登录重新启动；正在运行的任务可能中断。"
	if !s.runtime.daemon.Running() {
		impact = "daemon 当前未运行；确认后将直接使用当前登录启动 daemon。"
	}
	binding, err := s.currentConfirmBinding(session, "daemon_restart", "")
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法重启 daemon。")
		return
	}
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
	binding, err := s.currentConfirmBinding(session, "daemon_restart", "")
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法重启 daemon。")
		return
	}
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
