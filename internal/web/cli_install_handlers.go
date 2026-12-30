package web

import (
	"net/http"
	"strings"
)

// handleCLIInstall executes a prepared multica CLI install/upgrade after
// consuming a one-time confirmation token. It never accepts a caller-supplied
// binary path, download URL or force flag, and it never restarts the daemon.
func (s *Server) handleCLIInstall(w http.ResponseWriter, r *http.Request) {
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
	var req struct {
		ConfirmToken string `json:"confirm_token"`
	}
	if !decodeRequestJSON(w, r, &req) {
		return
	}
	token := strings.TrimSpace(req.ConfirmToken)
	if token == "" {
		writeJSONError(w, http.StatusBadRequest, "缺少确认令牌，请刷新页面后重新检测并确认。")
		return
	}
	if err := s.runtime.cliRecovery(); err != nil {
		writeJSONError(w, http.StatusConflict, sanitizeStepText(err.Error()))
		return
	}
	if s.cliWebUpgradeBusy() {
		writeJSONError(w, http.StatusConflict, "Web 管理服务正在升级，请稍后重试。")
		return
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
	binding, peekResult := s.confirm.Peek(token, session.id, CLIConfirmAction)
	switch peekResult {
	case ConfirmOK:
	case ConfirmStale:
		writeJSONError(w, http.StatusForbidden, "确认已过期，请重新检测并确认。")
		return
	default:
		writeJSONError(w, http.StatusForbidden, "确认已失效，请重新发起并确认。")
		return
	}
	data, valid := parseCLIConfirmPayload(binding.Payload)
	if !valid {
		s.confirm.Cancel(session.id, token)
		writeJSONError(w, http.StatusForbidden, "确认已失效，请重新发起并确认。")
		return
	}
	gate := s.runtime.refreshVersionGate()
	daemon := s.runtime.daemon.StatusView()
	plan, planErr := s.runtime.resolveCLIPlan(gate, daemon, data.Action, data.Version, data.Consent, s.cliWebUpgradeBusy())
	if planErr != nil {
		s.confirm.Cancel(session.id, token)
		writeJSON(w, planErr.status, map[string]any{"error": planErr.message, "code": planErr.code})
		return
	}
	if plan.BackupRequired && !plan.BackupConsent {
		s.confirm.Cancel(session.id, token)
		writeJSONError(w, http.StatusConflict, "目标位置已有非托管文件，需先确认备份后再提交。")
		return
	}
	if plan.Action != data.Action || plan.Version != data.Version || plan.Source != data.Source ||
		plan.InstallPath != data.InstallPath || plan.EffectivePath != data.EffectivePath ||
		plan.Target.signature() != data.TargetSig || plan.CurrentState != data.CurrentState ||
		plan.CurrentVersion != data.CurrentVer {
		s.confirm.Cancel(session.id, token)
		writeJSONError(w, http.StatusConflict, "本机状态已变化，请重新检测并确认。")
		return
	}
	ctx, captureErr := s.captureConfirmContext()
	if captureErr != nil {
		s.confirm.Cancel(session.id, token)
		writeJSONError(w, http.StatusConflict, "状态存储只读，无法执行 CLI 操作。")
		return
	}
	if result := s.confirm.Consume(token, s.runtime.cliBinding(ctx, session, plan)); result != ConfirmOK {
		if result == ConfirmStale {
			writeJSONError(w, http.StatusConflict, "本机状态或 daemon 已变化，请重新检测并确认。")
			return
		}
		writeJSONError(w, http.StatusForbidden, "确认已失效，请重新发起并确认。")
		return
	}
	op, startErr := s.runtime.ops.StartCLIOperationOwned(session.id, plan, release)
	if startErr != nil {
		writeJSONError(w, http.StatusConflict, sanitizeStepText(startErr.Error()))
		return
	}
	unlockOwned = false
	writeJSON(w, http.StatusAccepted, map[string]any{
		"operation_id": op.ID,
		"operation":    op,
	})
}
