package web

import (
	"errors"
	"net/http"
	"time"
)

func (s *Server) peekSessionFromRequest(r *http.Request) (sessionRecord, bool) {
	cookie, err := r.Cookie(s.sessionCookieName())
	if err != nil || cookie.Value == "" {
		return sessionRecord{}, false
	}
	return s.sessions.peekSession(cookie.Value)
}

// handleWebVersionAPI returns the backend-cached update state. It validates
// the admin session without touching its idle deadline so polling from an open
// page cannot keep an idle session alive, and it never calls GitHub directly.
func (s *Server) handleWebVersionAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.peekSessionFromRequest(r); !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	if s.updates == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "更新状态不可用")
		return
	}
	writeJSON(w, http.StatusOK, s.updates.snapshot())
}

// handleWebVersionCheck triggers one proactive GitHub Release check. Unlike
// the cached GET endpoint it requires an active session and CSRF token; a
// single check runs at a time and the fresh snapshot is always returned so the
// sidebar can link a discovered update to the upgrade button.
func (s *Server) handleWebVersionCheck(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var request struct{}
	if !decodeRequestJSON(w, r, &request) {
		return
	}
	if s.updates == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "更新状态不可用")
		return
	}
	if err := s.updates.checkNow(r.Context()); err != nil {
		if errors.Is(err, errUpdateCheckInProgress) {
			writeJSONError(w, http.StatusConflict, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": oneLineMessage(err.Error(), 120),
			"view":  s.updates.snapshot(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"view": s.updates.snapshot(),
	})
}

// handleWebUpgradeResultConsume returns and clears the persisted one-time
// upgrade result so the client can show the post-login dialog exactly once.
func (s *Server) handleWebUpgradeResultConsume(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var request struct{}
	if !decodeRequestJSON(w, r, &request) {
		return
	}
	if s.updates == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "更新状态不可用")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"result": s.updates.consumeUpgradeResult(),
	})
}

// handleWebUpgrade starts the standalone in-place upgrade. Container
// deployments are rejected server-side with a clear message; standalone
// requests re-check the release target on the server and never accept client
// supplied download URLs or commands.
func (s *Server) handleWebUpgrade(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var request struct{}
	if !decodeRequestJSON(w, r, &request) {
		return
	}
	if s.updates == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "更新状态不可用")
		return
	}
	if controller := http.NewResponseController(w); controller != nil {
		_ = controller.SetWriteDeadline(time.Now().Add(5 * time.Minute))
	}
	if s.runtime != nil && s.runtime.ops != nil && s.runtime.ops.cliOperationRunning() {
		writeJSONError(w, http.StatusConflict, "Multica CLI 操作正在进行，请稍后再升级管理服务。")
		return
	}
	outcome := s.updates.StartUpgrade(r.Context())
	if outcome.OK {
		writeJSON(w, outcome.Status, map[string]any{
			"ok":             true,
			"target_version": outcome.TargetVersion,
			"message":        outcome.Message,
		})
		return
	}
	writeJSON(w, outcome.Status, map[string]any{
		"ok":    false,
		"error": outcome.Error,
	})
}
