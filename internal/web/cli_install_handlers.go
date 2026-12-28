package web

import (
	"errors"
	"net/http"
)

// handleCLIInstall installs the verified multica CLI version into
// ~/.local/bin from the native Web console. It never accepts a caller-supplied
// binary path or download URL.
func (s *Server) handleCLIInstall(w http.ResponseWriter, r *http.Request) {
	session, ok := s.requireSessionAPI(w, r)
	if !ok {
		return
	}
	if !requireSessionCSRF(w, r, session) {
		return
	}
	if !s.cfg.NativeMode {
		writeJSONError(w, http.StatusForbidden, "仅原生独立部署模式支持在 Web 安装 multica CLI。")
		return
	}
	version := defaultCLIInstallVersion()
	result, err := InstallMulticaCLI(r.Context(), s.cfg, InstallCLIOptions{Version: version})
	if err != nil {
		status := http.StatusConflict
		if errors.Is(err, r.Context().Err()) {
			status = http.StatusRequestTimeout
		}
		writeJSON(w, status, map[string]any{"error": err.Error()})
		return
	}
	gate := s.runtime.refreshVersionGate()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": result.Version,
		"path":    result.Path,
		"backup":  result.Backup,
		"gate":    gate,
	})
}
