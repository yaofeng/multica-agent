package web

import (
	"bytes"
	"errors"
	"net/http"
	"strings"
)

type magpiePageData struct {
	View  MagpiePageView
	Shell ShellView
	CSRF  string
}

func magpieConfirmBinding(sessionID, action, payload string, snapshot State) ConfirmBinding {
	return ConfirmBinding{
		SessionID: sessionID,
		Action:    action,
		Payload:   payload,
		Mode:      magpieConfirmMode(snapshot),
		Revision:  snapshot.Revision,
	}
}

func writeMagpieConfirmFailure(w http.ResponseWriter, result ConfirmConsumeResult) {
	if result == ConfirmStale {
		writeJSONError(w, http.StatusConflict, "Magpie 连接或运行状态已变化，请重新确认。")
		return
	}
	writeJSONError(w, http.StatusForbidden, "确认已失效，请重新发起并确认。")
}

func (s *Server) renderMagpieFragment(name string, data any) string {
	if s.magpieTmpl == nil {
		return ""
	}
	var buffer bytes.Buffer
	if err := s.magpieTmpl.ExecuteTemplate(&buffer, name, data); err != nil {
		return ""
	}
	return buffer.String()
}

func (s *Server) renderOverviewMagpieCard(card *OverviewMagpie) string {
	if s.overviewTmpl == nil || card == nil {
		return ""
	}
	var buffer bytes.Buffer
	if err := s.overviewTmpl.ExecuteTemplate(&buffer, "overview-magpie-card-body", card); err != nil {
		return ""
	}
	return buffer.String()
}

func (s *Server) handleMagpiePage(w http.ResponseWriter, r *http.Request) {
	session, ok := s.sessionFromRequest(r)
	if !ok {
		if s.hasSessionCookie(r) {
			s.clearCookie(w, sessionCookieName)
		}
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	view := s.runtime.magpiePageView()
	s.renderTemplate(w, http.StatusOK, s.magpieTmpl, magpiePageData{
		View:  view,
		Shell: s.shellForMagpie(view),
		CSRF:  session.csrfToken,
	})
}

func (s *Server) handleMagpieAPI(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSessionAPI(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.magpiePageView())
}

type magpiePreviewResponse struct {
	MagpieSavePreview
	ConfirmToken string `json:"confirm_token,omitempty"`
	Message      string `json:"message,omitempty"`
}

func (s *Server) handleMagpiePreview(w http.ResponseWriter, r *http.Request) {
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
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法保存 Magpie 连接。")
		return
	}
	preview := s.runtime.magpiePreviewSave(req.Target, &snapshot)
	response := magpiePreviewResponse{MagpieSavePreview: preview}
	if preview.TargetValid && preview.AddressChanged {
		binding := magpieConfirmBinding(session.id, "magpie_address_change", "target="+preview.NormalizedAfter, snapshot)
		token, issueErr := s.confirm.Issue(binding)
		if issueErr != nil {
			writeJSONError(w, http.StatusInternalServerError, "internal error")
			return
		}
		response.ConfirmToken = token
		response.Message = MagpieAddressChangeText
	}
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handleMagpieSave(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	var req struct {
		Target       string `json:"target"`
		APIKey       string `json:"api_key"`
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
	s.runtime.magpieRenderMu.Lock()
	defer s.runtime.magpieRenderMu.Unlock()
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法保存 Magpie 连接。")
		return
	}
	preview := s.runtime.magpiePreviewSave(req.Target, &snapshot)
	if !preview.TargetValid {
		payload := map[string]string{"error": preview.Error}
		if preview.Suggestion != "" {
			payload["suggestion"] = preview.Suggestion
		}
		writeJSON(w, http.StatusBadRequest, payload)
		return
	}
	keyInput := strings.TrimRight(req.APIKey, "\r\n")
	if preview.AddressChanged && keyInput == "" {
		writeJSONError(w, http.StatusBadRequest, "地址已变化，请重新输入密钥；旧密钥不会发送到新目标。")
		return
	}
	if keyInput == "" && preview.RequiresKey {
		writeJSONError(w, http.StatusBadRequest, "请填写 Magpie 密钥。")
		return
	}
	if keyInput != "" {
		if _, keyErr := normalizeMagpieKey(keyInput); keyErr != nil {
			writeJSONError(w, http.StatusBadRequest, keyErr.Error())
			return
		}
	}
	if preview.AddressChanged {
		if req.ConfirmToken == "" {
			writeJSONError(w, http.StatusConflict, "地址已变化，请确认后再保存。")
			return
		}
		binding := magpieConfirmBinding(session.id, "magpie_address_change", "target="+preview.NormalizedAfter, snapshot)
		if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
			writeMagpieConfirmFailure(w, result)
			return
		}
	}
	if err := s.runtime.saveMagpieConnectionLocked(MagpieSaveInput{Target: req.Target, APIKey: req.APIKey}); err != nil {
		var targetErr *MagpieTargetError
		if errors.As(err, &targetErr) {
			payload := map[string]string{"error": targetErr.Message}
			if targetErr.Suggestion != "" {
				payload["suggestion"] = targetErr.Suggestion
			}
			writeJSON(w, http.StatusBadRequest, payload)
			return
		}
		s.writeRuntimeMutationError(w, err)
		return
	}
	s.invalidateHarnessProbeCache()
	writeJSON(w, http.StatusOK, s.runtime.magpiePageView())
}

func (s *Server) handleMagpieClearConfirm(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除 Magpie 连接。")
		return
	}
	token, err := s.confirm.Issue(magpieConfirmBinding(session.id, "magpie_clear", "", snapshot))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"confirm_token": token,
		"message":       MagpieClearImpactText,
	})
}

func (s *Server) handleMagpieClear(w http.ResponseWriter, r *http.Request) {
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
	s.runtime.magpieRenderMu.Lock()
	defer s.runtime.magpieRenderMu.Unlock()
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法清除 Magpie 连接。")
		return
	}
	binding := magpieConfirmBinding(session.id, "magpie_clear", "", snapshot)
	if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
		writeMagpieConfirmFailure(w, result)
		return
	}
	if err := s.runtime.clearMagpieLocked(); err != nil {
		s.writeRuntimeMutationError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.runtime.magpiePageView())
}

func (s *Server) handleMagpieRestoreConfirm(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	snapshot, err := s.runtime.store.Snapshot()
	if err != nil {
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法恢复 Magpie 继承配置。")
		return
	}
	token, err := s.confirm.Issue(magpieConfirmBinding(session.id, "magpie_restore", "", snapshot))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"confirm_token": token,
		"message":       MagpieRestoreImpactText,
	})
}

func (s *Server) handleMagpieRestore(w http.ResponseWriter, r *http.Request) {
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
	s.runtime.magpieRenderMu.Lock()
	committed := false
	func() {
		defer s.runtime.magpieRenderMu.Unlock()
		defer release()
		if hook := s.runtime.magpieRestoreHook; hook != nil {
			hook()
		}
		snapshot, err := s.runtime.store.Snapshot()
		if err != nil {
			writeJSONError(w, http.StatusConflict, "状态存储只读，无法恢复 Magpie 继承配置。")
			return
		}
		binding := magpieConfirmBinding(session.id, "magpie_restore", "", snapshot)
		if result := s.confirm.Consume(req.ConfirmToken, binding); result != ConfirmOK {
			writeMagpieConfirmFailure(w, result)
			return
		}
		if err := s.runtime.restoreMagpieLocked(); err != nil {
			s.writeRuntimeMutationError(w, err)
			return
		}
		committed = true
	}()
	if !committed {
		return
	}
	// The restore transaction has committed and both locks are released; run
	// the same startup auto-config asynchronously without blocking this reply.
	s.runtime.startRestoreMagpieStartupRender()
	writeJSON(w, http.StatusOK, s.runtime.magpiePageView())
}

func (s *Server) writeMagpieResult(w http.ResponseWriter, view MagpiePageView, query *MagpieQueryView, queryFailure *FailureInfo, models *MagpieModelsView, modelsFailure *FailureInfo) {
	if failure := firstFailure(queryFailure, modelsFailure); failure != nil {
		if queryFailure != nil {
			view.Query = nil
			view.QueryFailure = queryFailure
		}
		if modelsFailure != nil {
			view.Models = nil
			view.ModelsFailure = modelsFailure
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":          false,
			"failure":     failure,
			"query":       query,
			"models":      models,
			"view":        view,
			"status_html": s.renderMagpieFragment("magpie-status-body", view),
			"query_html":  s.renderMagpieFragment("magpie-query-result", view),
			"models_html": s.renderMagpieFragment("magpie-models-result", view),
		})
		return
	}
	if query != nil {
		view.Query = query
		view.QueryFailure = nil
	}
	if models != nil {
		view.Models = models
		view.ModelsFailure = nil
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"failure":     nil,
		"query":       query,
		"models":      models,
		"view":        view,
		"status_html": s.renderMagpieFragment("magpie-status-body", view),
		"query_html":  s.renderMagpieFragment("magpie-query-result", view),
		"models_html": s.renderMagpieFragment("magpie-models-result", view),
	})
}

func firstFailure(failures ...*FailureInfo) *FailureInfo {
	for _, failure := range failures {
		if failure != nil {
			return failure
		}
	}
	return nil
}

func (s *Server) handleMagpieKeyQuery(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	query, failure := s.runtime.magpieQuery()
	view := s.runtime.magpiePageView()
	s.writeMagpieResult(w, view, query, failure, nil, nil)
}

func (s *Server) handleMagpieModelsRefresh(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	models, failure := s.runtime.magpieRefreshModels()
	view := s.runtime.magpiePageView()
	s.writeMagpieResult(w, view, nil, nil, models, failure)
}

func (s *Server) writeMagpieMCPResult(w http.ResponseWriter, view MagpiePageView, failure *FailureInfo) {
	queryTime := ""
	if view.MCPDirectory != nil {
		queryTime = view.MCPDirectory.At
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             failure == nil,
		"failure":        failure,
		"view":           view,
		"directory_html": s.renderMagpieFragment("magpie-mcp-directory", view),
		"hub_html":       s.renderMagpieFragment("magpie-mcp-hub", view),
		"query_time":     queryTime,
	})
}

func (s *Server) handleMagpieMCPDirectory(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	_, failure := s.runtime.magpieMCPDirectory()
	view := s.runtime.magpiePageView()
	if failure != nil {
		view.MCPDirectory = nil
		view.MCPDirectoryFailure = failure
	}
	s.writeMagpieMCPResult(w, view, failure)
}

func (s *Server) handleMagpieMCPHub(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	_, failure := s.runtime.magpieMCPHub()
	view := s.runtime.magpiePageView()
	if failure != nil {
		view.MCPHub = nil
		view.MCPHubFailure = failure
	}
	s.writeMagpieMCPResult(w, view, failure)
}

func (s *Server) handleMagpieStartupRetry(w http.ResponseWriter, r *http.Request) {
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
	_, failure, conflict := s.runtime.retryMagpieStartupRender()
	if conflict != "" {
		writeJSONError(w, http.StatusConflict, conflict)
		return
	}
	view := s.runtime.magpiePageView()
	card := overviewMagpieFor(view)
	okResult := failure == nil && view.StartupRender != nil && view.StartupRender.Status == magpieStartupStatusSuccess
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             okResult,
		"failure":        failure,
		"startup_render": view.StartupRender,
		"view":           view,
		"status_html":    s.renderMagpieFragment("magpie-status-body", view),
		"card_html":      s.renderOverviewMagpieCard(card),
	})
}

func (s *Server) handleMagpieStartupRenderStatus(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireSessionAPI(w, r); !ok {
		return
	}
	view := s.runtime.magpiePageView()
	card := overviewMagpieFor(view)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"startup_render": view.StartupRender,
		"view":           view,
		"status_html":    s.renderMagpieFragment("magpie-status-body", view),
		"card_html":      s.renderOverviewMagpieCard(card),
	})
}
