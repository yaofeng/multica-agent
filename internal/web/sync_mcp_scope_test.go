package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/yaofeng/multica-agent/internal/render"
)

type syncMCPTestGateway struct {
	mu              sync.Mutex
	directoryStatus int
	directoryBody   string
	hubStatus       int
	hubBody         string
	modelsStatus    int
	modelsBody      string
}

func newSyncMCPTestGateway(t *testing.T, state *syncMCPTestGateway) *magpieTestGateway {
	t.Helper()
	if state.directoryStatus == 0 {
		state.directoryStatus = http.StatusOK
	}
	if state.directoryBody == "" {
		state.directoryBody = magpieTestMCPDirectoryBody
	}
	if state.hubStatus == 0 {
		state.hubStatus = http.StatusOK
	}
	if state.hubBody == "" {
		state.hubBody = `{"mcp_hub":true}`
	}
	if state.modelsStatus == 0 {
		state.modelsStatus = http.StatusOK
	}
	if state.modelsBody == "" {
		state.modelsBody = magpieTestModelsBody
	}
	return newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		dirStatus, dirBody := state.directoryStatus, state.directoryBody
		hubStatus, hubBody := state.hubStatus, state.hubBody
		modelsStatus, modelsBody := state.modelsStatus, state.modelsBody
		state.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/magpie/me"):
			magpieWriteJSON(w, http.StatusOK, magpieTestQueryBody)
		case strings.HasSuffix(r.URL.Path, "/v1/models"):
			magpieWriteJSON(w, modelsStatus, modelsBody)
		case strings.HasSuffix(r.URL.Path, "/v1/magpie/mcp"):
			magpieWriteJSON(w, dirStatus, dirBody)
		case strings.HasSuffix(r.URL.Path, "/v1"):
			magpieWriteJSON(w, hubStatus, hubBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func (s *syncMCPTestGateway) setDirectory(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.directoryStatus = status
	s.directoryBody = body
}

func (s *syncMCPTestGateway) setModels(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.modelsStatus = status
	s.modelsBody = body
}

func syncMCPPreview(t *testing.T, srv *Server, session *http.Cookie, csrf string, body map[string]any) (SyncPreviewView, string) {
	t.Helper()
	code, payload := syncPreviewCall(t, srv, session, csrf, body)
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	response := decodeSyncPreview(t, payload)
	if response.Preview == nil {
		t.Fatalf("preview response missing preview: %v", payload)
	}
	return *response.Preview, response.ConfirmToken
}

func syncMCPApply(t *testing.T, srv *Server, session *http.Cookie, csrf, token string) map[string]any {
	t.Helper()
	if token == "" {
		t.Fatal("missing confirm token")
	}
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	opID, _ := payload["operation_id"].(string)
	if opID == "" {
		t.Fatalf("apply response missing operation_id: %v", payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, opID)
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
	result, _ := op["result"].(map[string]any)
	if result == nil {
		t.Fatalf("operation result missing: %v", op)
	}
	return result
}

func syncMCPSelectionNames(view SyncSelectionView) []string {
	out := make([]string, 0, len(view.MCPServices))
	for _, service := range view.MCPServices {
		out = append(out, service.Name)
	}
	return out
}

func syncMCPResultItem(result map[string]any, tool string) map[string]any {
	targets, _ := result["targets"].([]any)
	for _, raw := range targets {
		item, _ := raw.(map[string]any)
		if item["tool"] == tool {
			return item
		}
	}
	return nil
}

func syncMCPManifestCounts(entries []render.MCPOwnedEntry) map[string]int {
	out := make(map[string]int)
	for _, entry := range entries {
		out[entry.Tool]++
	}
	return out
}

func TestSyncDynamicMCPAllModeScopeCleanupAndManifest(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)

	allBody := map[string]any{
		"targets":      []string{"dsh", "codex", "claude"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "all",
		"mcp_services": []string{},
	}
	preview, token := syncMCPPreview(t, srv, session, csrf, allBody)
	if preview.Selection.MCPLegacy || preview.Selection.MCPMode != "all" {
		t.Fatalf("all selection = %+v", preview.Selection)
	}
	names := syncMCPSelectionNames(preview.Selection)
	want := []string{"magpie-web-search", "magpie-image-gen", "magpie-vision", "example-docs", "magpie-hub"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("all selection names = %v, want %v", names, want)
	}
	if !preview.Confirmable || token == "" {
		t.Fatalf("all preview confirmable=%v token=%q", preview.Confirmable, token)
	}
	result := syncMCPApply(t, srv, session, csrf, token)
	for _, tool := range []string{"dsh", "codex", "claude"} {
		item := syncMCPResultItem(result, tool)
		if item == nil || item["result"] != "written" {
			t.Fatalf("%s item = %v", tool, item)
		}
	}
	syncState := mustSyncState(t, srv)
	if syncState.Sync.MCPMode != "all" || len(syncState.Sync.MCPServices) != len(want) {
		t.Fatalf("state mcp scope = mode %q services %+v", syncState.Sync.MCPMode, syncState.Sync.MCPServices)
	}
	manifestCounts := syncMCPManifestCounts(syncState.Sync.MCPManifest)
	if manifestCounts["dsh"] != 5 || manifestCounts["codex"] != 5 || manifestCounts["claude"] != 5 {
		t.Fatalf("manifest counts = %v", manifestCounts)
	}
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
	if raw, err := os.ReadFile(dshPath); err != nil {
		t.Fatalf("read DSH config: %v", err)
	} else {
		text := string(raw)
		for _, name := range want {
			if !strings.Contains(text, name) {
				t.Fatalf("DSH config missing %q:\n%s", name, text)
			}
		}
		if strings.Contains(text, "external.example") || strings.Contains(text, "SECRET_EXTERNAL_URL") {
			t.Fatalf("DSH config leaked external URL:\n%s", text)
		}
	}

	customBody := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{"magpie-web-search"},
	}
	customPreview, _ := syncMCPPreview(t, srv, session, csrf, customBody)
	if got := syncMCPSelectionNames(customPreview.Selection); strings.Join(got, ",") != "magpie-web-search" {
		t.Fatalf("custom selection = %v", got)
	}
	if len(customPreview.Cleanup) != 4 {
		t.Fatalf("cleanup candidates = %+v", customPreview.Cleanup)
	}
	var imageID string
	for _, candidate := range customPreview.Cleanup {
		if candidate.Service == "magpie-image-gen" {
			imageID = candidate.ID
		}
		if !candidate.Deletable || candidate.Selected {
			t.Fatalf("cleanup candidate should be deletable and unselected: %+v", candidate)
		}
	}
	if imageID == "" {
		t.Fatal("cleanup candidates did not include magpie-image-gen")
	}

	cleanupBody := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{"magpie-web-search"},
		"mcp_cleanup":  []string{imageID},
	}
	cleanupPreview, cleanupToken := syncMCPPreview(t, srv, session, csrf, cleanupBody)
	if cleanupPreview.Changes == 0 || !cleanupPreview.HasChanges {
		t.Fatalf("cleanup preview changes = %d", cleanupPreview.Changes)
	}
	selectedFound := false
	for _, candidate := range cleanupPreview.Cleanup {
		if candidate.ID == imageID {
			selectedFound = candidate.Selected && candidate.Deletable
		}
	}
	if !selectedFound {
		t.Fatalf("selected cleanup candidate not marked: %+v", cleanupPreview.Cleanup)
	}
	result = syncMCPApply(t, srv, session, csrf, cleanupToken)
	item := syncMCPResultItem(result, "dsh")
	if item == nil || item["result"] != "written" {
		t.Fatalf("dsh cleanup item = %v", item)
	}
	cleanupResults, _ := item["cleanup"].([]any)
	if len(cleanupResults) != 4 {
		t.Fatalf("cleanup result = %v", item["cleanup"])
	}
	for _, raw := range cleanupResults {
		candidate, _ := raw.(map[string]any)
		if candidate["id"] == imageID {
			if candidate["deleted"] != true {
				t.Fatalf("selected cleanup not deleted: %v", candidate)
			}
		} else if candidate["deleted"] == true {
			t.Fatalf("unselected cleanup marked deleted: %v", candidate)
		}
	}
	if raw, err := os.ReadFile(dshPath); err != nil {
		t.Fatalf("read DSH config: %v", err)
	} else {
		text := string(raw)
		if strings.Contains(text, "magpie-image-gen") {
			t.Fatalf("DSH config still contains deleted service:\n%s", text)
		}
		for _, keep := range []string{"magpie-web-search", "magpie-vision", "example-docs", "magpie-hub"} {
			if !strings.Contains(text, keep) {
				t.Fatalf("DSH config lost retained service %q:\n%s", keep, text)
			}
		}
	}
	syncState = mustSyncState(t, srv)
	if syncState.Sync.MCPMode != "custom" || len(syncState.Sync.MCPServices) != 1 || syncState.Sync.MCPServices[0].Name != "magpie-web-search" {
		t.Fatalf("custom state scope = %q %+v", syncState.Sync.MCPMode, syncState.Sync.MCPServices)
	}
	if got := syncMCPManifestCounts(syncState.Sync.MCPManifest); got["dsh"] != 4 || got["codex"] != 5 || got["claude"] != 5 {
		t.Fatalf("manifest after cleanup = %v", got)
	}

	invalidBody := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{"magpie-web-search"},
		"mcp_cleanup":  []string{"dsh|/bogus|magpie-image-gen"},
	}
	if code, payload := syncPreviewCall(t, srv, session, csrf, invalidBody); code != http.StatusBadRequest {
		t.Fatalf("invalid cleanup code=%d payload=%v", code, payload)
	}
	unselectedNames := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{"not-a-service"},
	}
	if code, payload := syncPreviewCall(t, srv, session, csrf, unselectedNames); code != http.StatusBadRequest {
		t.Fatalf("invalid service code=%d payload=%v", code, payload)
	}
}

func TestSyncDynamicMCPLegacyMigrationAndStopScope(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)

	legacyPreview, legacyToken := syncMCPPreview(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
	if !legacyPreview.Selection.MCPLegacy || legacyPreview.Selection.MCPMode != "" {
		t.Fatalf("legacy selection = %+v", legacyPreview.Selection)
	}
	syncMCPApply(t, srv, session, csrf, legacyToken)
	current := mustSyncState(t, srv)
	if current.Sync.MCPMode != "" || len(current.Sync.MCPServices) != 0 {
		t.Fatalf("legacy state mcp = %q %+v", current.Sync.MCPMode, current.Sync.MCPServices)
	}
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
	if raw, err := os.ReadFile(dshPath); err != nil {
		t.Fatalf("read legacy DSH config: %v", err)
	} else {
		for _, name := range []string{"magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub"} {
			if !strings.Contains(string(raw), name) {
				t.Fatalf("legacy DSH config missing %q:\n%s", name, raw)
			}
		}
	}

	migrateBody := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{"magpie-web-search"},
	}
	migratePreview, migrateToken := syncMCPPreview(t, srv, session, csrf, migrateBody)
	if migratePreview.Selection.MCPLegacy || migratePreview.Selection.MCPMode != "custom" {
		t.Fatalf("migrated selection = %+v", migratePreview.Selection)
	}
	if !migratePreview.ScopeChanged || !migratePreview.Confirmable || migrateToken == "" {
		t.Fatalf("migration preview scopeChanged=%v confirmable=%v token=%q", migratePreview.ScopeChanged, migratePreview.Confirmable, migrateToken)
	}
	var imageID, hubID string
	for _, candidate := range migratePreview.Cleanup {
		if !candidate.Deletable || candidate.Selected {
			t.Fatalf("legacy cleanup candidate = %+v", candidate)
		}
		switch candidate.Service {
		case "magpie-image-gen":
			imageID = candidate.ID
		case "magpie-hub":
			hubID = candidate.ID
		}
	}
	if imageID == "" || hubID == "" {
		t.Fatalf("legacy cleanup candidates = %+v", migratePreview.Cleanup)
	}
	syncMCPApply(t, srv, session, csrf, migrateToken)
	current = mustSyncState(t, srv)
	if current.Sync.MCPMode != "custom" || len(current.Sync.MCPServices) != 1 || current.Sync.MCPServices[0].Name != "magpie-web-search" {
		t.Fatalf("migrated state mcp = %q %+v", current.Sync.MCPMode, current.Sync.MCPServices)
	}
	if got := syncMCPManifestCounts(current.Sync.MCPManifest); got["dsh"] != 4 {
		t.Fatalf("manifest after migration = %v", got)
	}

	deleteBody := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{},
		"mcp_cleanup":  []string{imageID},
	}
	deletePreview, deleteToken := syncMCPPreview(t, srv, session, csrf, deleteBody)
	if !deletePreview.HasChanges || deleteToken == "" {
		t.Fatalf("delete preview = %+v", deletePreview)
	}
	syncMCPApply(t, srv, session, csrf, deleteToken)
	if raw, err := os.ReadFile(dshPath); err != nil {
		t.Fatalf("read DSH config: %v", err)
	} else if strings.Contains(string(raw), "magpie-image-gen") {
		t.Fatalf("DSH config still contains magpie-image-gen:\n%s", raw)
	}
	current = mustSyncState(t, srv)
	if current.Sync.MCPMode != "custom" || len(current.Sync.MCPServices) != 0 {
		t.Fatalf("empty custom state mcp = %q %+v", current.Sync.MCPMode, current.Sync.MCPServices)
	}
	if got := syncMCPManifestCounts(current.Sync.MCPManifest); got["dsh"] != 3 {
		t.Fatalf("manifest after delete = %v", got)
	}

	stopBody := map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{"models"},
		"mcp_mode":     "custom",
		"mcp_services": []string{},
		"mcp_cleanup":  []string{hubID},
	}
	stopPreview, stopToken := syncMCPPreview(t, srv, session, csrf, stopBody)
	if !stopPreview.ScopeChanged || !stopPreview.Confirmable || len(stopPreview.Selection.Contents) != 1 || stopPreview.Selection.Contents[0] != "models" {
		t.Fatalf("stop preview = %+v", stopPreview)
	}
	if !stopPreview.HasChanges || stopToken == "" {
		t.Fatalf("stop cleanup preview changes=%d token=%q", stopPreview.Changes, stopToken)
	}
	syncMCPApply(t, srv, session, csrf, stopToken)
	current = mustSyncState(t, srv)
	if strings.Join(current.Sync.Contents, ",") != "models" || current.Sync.MCPMode != "" || len(current.Sync.MCPServices) != 0 {
		t.Fatalf("stopped state = %+v", current.Sync)
	}
	if got := syncMCPManifestCounts(current.Sync.MCPManifest); got["dsh"] != 2 {
		t.Fatalf("manifest after stop = %v", got)
	}
	if raw, err := os.ReadFile(dshPath); err != nil {
		t.Fatalf("read DSH config: %v", err)
	} else {
		if strings.Contains(string(raw), "magpie-hub") {
			t.Fatalf("DSH config still contains stopped hub:\n%s", raw)
		}
		for _, keep := range []string{"magpie-web-search", "magpie-vision"} {
			if !strings.Contains(string(raw), keep) {
				t.Fatalf("DSH config lost retained %q:\n%s", keep, raw)
			}
		}
	}
}

func TestSyncMCPModelsOnlyAndMCPOnlyQueryIndependence(t *testing.T) {
	t.Run("models only ignores MCP directory failure after dynamic scope", func(t *testing.T) {
		state := &syncMCPTestGateway{}
		g := newSyncMCPTestGateway(t, state)
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		_, token := syncMCPPreview(t, srv, session, csrf, map[string]any{
			"targets":      []string{"dsh"},
			"contents":     []string{"mcp"},
			"mcp_mode":     "custom",
			"mcp_services": []string{"magpie-web-search"},
		})
		syncMCPApply(t, srv, session, csrf, token)
		state.setDirectory(http.StatusInternalServerError, `{"error":"down"}`)
		state.mu.Lock()
		state.hubStatus = http.StatusInternalServerError
		state.hubBody = `{"error":"down"}`
		state.mu.Unlock()
		before := len(g.requestSnapshot())
		body := map[string]any{
			"targets":      []string{"dsh"},
			"contents":     []string{"models"},
			"mcp_mode":     "custom",
			"mcp_services": []string{},
			"mcp_cleanup":  []string{},
		}
		preview, _ := syncMCPPreview(t, srv, session, csrf, body)
		if len(preview.Selection.Contents) != 1 || preview.Selection.Contents[0] != "models" {
			t.Fatalf("models-only selection = %+v", preview.Selection)
		}
		requests := g.requestSnapshot()[before:]
		if len(requests) != 1 || requests[0].Path != "/v1/models" {
			t.Fatalf("models-only preview gateway requests = %+v", requests)
		}
	})

	t.Run("mcp only ignores model list failure", func(t *testing.T) {
		state := &syncMCPTestGateway{modelsStatus: http.StatusInternalServerError, modelsBody: `{"error":"down"}`}
		g := newSyncMCPTestGateway(t, state)
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK || payload["ok"] != true {
			t.Fatalf("key query code=%d payload=%v", code, payload)
		}
		before := len(g.requestSnapshot())
		preview, token := syncMCPPreview(t, srv, session, csrf, map[string]any{
			"targets":      []string{"dsh"},
			"contents":     []string{"mcp"},
			"mcp_mode":     "all",
			"mcp_services": []string{},
		})
		if preview.Selection.MCPLegacy || preview.Selection.MCPMode != "all" || len(preview.Selection.MCPServices) != 5 || token == "" {
			t.Fatalf("mcp-only preview = %+v token=%q", preview.Selection, token)
		}
		requests := g.requestSnapshot()[before:]
		for _, request := range requests {
			if request.Path == "/v1/models" {
				t.Fatalf("mcp-only preview contacted /v1/models: %+v", requests)
			}
		}
		paths := make([]string, 0, len(requests))
		for _, request := range requests {
			paths = append(paths, request.Path)
		}
		if !strings.Contains(strings.Join(paths, ","), "/v1/magpie/mcp") {
			t.Fatalf("mcp-only preview did not query directory: %+v", requests)
		}
	})
}

func TestSyncMCPRefreshEndpointAndFailure(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, _ := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("key query code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/mcp/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("refresh code=%d payload=%v", code, payload)
	}
	var scope SyncMCPScopeView
	raw, _ := json.Marshal(payload["mcp_scope"])
	if err := json.Unmarshal(raw, &scope); err != nil {
		t.Fatalf("decode scope: %v", err)
	}
	if scope.Status != "ready" || scope.Mode != "all" || !scope.HubReported || scope.SelectedCount != 5 || scope.TotalCount != 5 || len(scope.Groups) != 3 {
		t.Fatalf("scope = %+v", scope)
	}
	var sawExternal, sawHub bool
	for _, group := range scope.Groups {
		for _, option := range group.Options {
			if option.Group == syncMCPGroupExternal && option.Name == "example-docs" && option.Checked {
				sawExternal = true
			}
			if option.Group == syncMCPGroupHub && option.Name == "magpie-hub" && option.Checked {
				sawHub = true
			}
		}
	}
	if !sawExternal || !sawHub {
		t.Fatalf("scope groups = %+v", scope.Groups)
	}

	state.setDirectory(http.StatusInternalServerError, `{"error":"down"}`)
	state.mu.Lock()
	state.hubStatus = http.StatusInternalServerError
	state.hubBody = `{"error":"down"}`
	state.mu.Unlock()
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/mcp/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false || payload["failure"] == nil {
		t.Fatalf("failed refresh code=%d payload=%v", code, payload)
	}
	scope = SyncMCPScopeView{}
	raw, _ = json.Marshal(payload["mcp_scope"])
	if err := json.Unmarshal(raw, &scope); err != nil {
		t.Fatalf("decode failed scope: %v", err)
	}
	if scope.Status != "failed" || scope.Failure == nil {
		t.Fatalf("failed scope = %+v", scope)
	}
}

func TestSyncMCPPreviewRejectsEmptyFreshScope(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, _ := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	code, payload := syncPreviewCall(t, srv, session, csrf, map[string]any{
		"targets":      []string{"dsh"},
		"contents":     []string{},
		"mcp_mode":     "custom",
		"mcp_services": []string{},
		"mcp_cleanup":  []string{},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("empty fresh scope code=%d payload=%v", code, payload)
	}
}

func TestSyncDynamicMCPReconcileRestoresOnlyConfirmedServices(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": syncTestKey,
	})
	if code != http.StatusOK {
		t.Fatalf("save takeover code=%d payload=%v", code, payload)
	}
	syncQueryAndRefresh(t, srv, session, csrf)
	body := map[string]any{
		"targets":       []string{"dsh", "codex"},
		"contents":      []string{"models", "mcp"},
		"default_model": "demo/base",
		"mcp_mode":      "custom",
		"mcp_services":  []string{"magpie-web-search"},
	}
	_, token := syncMCPPreview(t, srv, session, csrf, body)
	syncMCPApply(t, srv, session, csrf, token)
	current := mustSyncState(t, srv)
	if current.Sync.MCPMode != "custom" || len(current.Sync.MCPServices) != 1 {
		t.Fatalf("dynamic state = %q %+v", current.Sync.MCPMode, current.Sync.MCPServices)
	}
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
	codexPath := filepath.Join(env.cfg.Home, ".codex", "config.toml")
	for _, path := range []string{dshPath, codexPath} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove %s: %v", path, err)
		}
	}
	srv.runtime.startupSyncReconcile()
	view := waitSyncReconcileTerminal(t, srv, session)
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusOK {
		t.Fatalf("reconcile view = %+v", view.Reconcile)
	}
	for _, path := range []string{dshPath, codexPath} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read restored %s: %v", path, err)
		}
		text := string(raw)
		if !strings.Contains(text, "magpie-web-search") {
			t.Fatalf("restored %s missing confirmed service:\n%s", path, text)
		}
		for _, unselected := range []string{"magpie-image-gen", "magpie-vision", "magpie-hub", "example-docs"} {
			if strings.Contains(text, unselected) {
				t.Fatalf("reconcile expanded MCP scope with %q in %s:\n%s", unselected, path, text)
			}
		}
	}
	current = mustSyncState(t, srv)
	if got := syncMCPManifestCounts(current.Sync.MCPManifest); got["dsh"] != 1 || got["codex"] != 1 {
		t.Fatalf("manifest after reconcile = %v", got)
	}
}

func TestSyncDynamicMCPZeroSelectedClaudeDoesNotCreateConfig(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)

	body := map[string]any{
		"targets":      []string{"claude"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{},
	}
	preview, token := syncMCPPreview(t, srv, session, csrf, body)
	if preview.Selection.MCPLegacy || preview.Selection.MCPMode != "custom" || len(preview.Selection.MCPServices) != 0 {
		t.Fatalf("zero-service selection = %+v", preview.Selection)
	}
	result := syncMCPApply(t, srv, session, csrf, token)
	item := syncMCPResultItem(result, "claude")
	if item == nil || item["result"] != "unchanged" {
		t.Fatalf("claude zero-service item = %v", item)
	}
	configPath := filepath.Join(env.cfg.Home, ".claude.json")
	if _, err := os.Stat(configPath); !os.IsNotExist(err) {
		t.Fatalf("zero-service dynamic MCP created .claude.json: %v", err)
	}
}

func TestSyncScopeErrorMarkupStaysOutsideScrollableBody(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("templates", "sync.html"))
	if err != nil {
		t.Fatalf("read sync.html: %v", err)
	}
	html := string(raw)
	errorIdx := strings.Index(html, `id="harness-sync-scope-error"`)
	bodyIdx := strings.Index(html, `class="harness-drawer-body harness-side-body"`)
	if errorIdx < 0 {
		t.Fatal("sync.html missing scope error element")
	}
	if bodyIdx < 0 {
		t.Fatal("sync.html missing scope drawer body")
	}
	if errorIdx > bodyIdx {
		t.Fatal("scope error element sits inside the scrollable drawer body instead of remaining visible in the initial viewport")
	}
}

func TestSyncEmptyTargetMCPChangeContract(t *testing.T) {
	t.Run("fresh empty targets rejected without confirmed MCP scope", func(t *testing.T) {
		state := &syncMCPTestGateway{}
		g := newSyncMCPTestGateway(t, state)
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		for _, body := range []map[string]any{
			{"targets": []string{}, "contents": []string{"mcp"}, "mcp_mode": "custom", "mcp_services": []string{}},
			{"targets": []string{}, "contents": []string{}, "mcp_mode": "custom", "mcp_services": []string{}, "mcp_cleanup": []string{}},
			{"targets": []string{}, "contents": []string{"mcp"}},
		} {
			code, payload := syncPreviewCall(t, srv, session, csrf, body)
			if code != http.StatusBadRequest || payload["error"] != "请至少选择一个工具。" {
				t.Fatalf("fresh empty targets %v code=%d payload=%v, want 400 请至少选择一个工具。", body, code, payload)
			}
		}
	})

	t.Run("confirmed MCP scope allows empty targets scope-only and cleanup contract", func(t *testing.T) {
		state := &syncMCPTestGateway{}
		g := newSyncMCPTestGateway(t, state)
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)

		initialBody := map[string]any{
			"targets":      []string{"dsh", "codex"},
			"contents":     []string{"mcp"},
			"mcp_mode":     "custom",
			"mcp_services": []string{"magpie-web-search", "magpie-image-gen", "magpie-vision"},
		}
		_, initialToken := syncMCPPreview(t, srv, session, csrf, initialBody)
		syncMCPApply(t, srv, session, csrf, initialToken)

		emptyBody := map[string]any{
			"targets":      []string{},
			"contents":     []string{},
			"mcp_mode":     "custom",
			"mcp_services": []string{},
			"mcp_cleanup":  []string{},
		}
		preview, token := syncMCPPreview(t, srv, session, csrf, emptyBody)
		if len(preview.Selection.Targets) != 0 {
			t.Fatalf("empty target selection targets = %v", preview.Selection.Targets)
		}
		if !preview.ScopeChanged || !preview.ScopeOnly || !preview.Confirmable || token == "" {
			t.Fatalf("empty target scope-only preview = %+v token=%q", preview, token)
		}
		if preview.HasChanges || preview.Changes != 0 {
			t.Fatalf("empty target scope-only preview changed files: %+v", preview)
		}
		if len(preview.Cleanup) == 0 {
			t.Fatalf("empty target preview missing cleanup candidates from confirmed targets")
		}

		mcpContentPreview, _ := syncMCPPreview(t, srv, session, csrf, map[string]any{
			"targets":      []string{},
			"contents":     []string{"mcp"},
			"mcp_mode":     "custom",
			"mcp_services": []string{},
			"mcp_cleanup":  []string{},
		})
		if len(mcpContentPreview.Selection.Targets) != 0 || !mcpContentPreview.ScopeOnly || len(mcpContentPreview.Cleanup) == 0 {
			t.Fatalf("empty target mcp-content preview = %+v", mcpContentPreview)
		}

		selectedServicePreview, _ := syncMCPPreview(t, srv, session, csrf, map[string]any{
			"targets":      []string{},
			"contents":     []string{"mcp"},
			"mcp_mode":     "custom",
			"mcp_services": []string{"magpie-web-search"},
			"mcp_cleanup":  []string{},
		})
		if selectedServicePreview.HasChanges || !selectedServicePreview.ScopeOnly {
			t.Fatalf("empty target selected-service preview must stay scope-only: %+v", selectedServicePreview)
		}
		if raw, err := os.ReadFile(filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")); err != nil {
			t.Fatalf("read DSH config: %v", err)
		} else if !strings.Contains(string(raw), "magpie-image-gen") {
			t.Fatalf("scope-only preview changed DSH config:\n%s", raw)
		}

		candidate := preview.Cleanup[0]
		cleanupBody := map[string]any{
			"targets":      []string{},
			"contents":     []string{},
			"mcp_mode":     "custom",
			"mcp_services": []string{},
			"mcp_cleanup":  []string{candidate.ID},
		}
		cleanupPreview, cleanupToken := syncMCPPreview(t, srv, session, csrf, cleanupBody)
		if !cleanupPreview.HasChanges || !cleanupPreview.Confirmable || cleanupToken == "" {
			t.Fatalf("empty target cleanup preview = %+v token=%q", cleanupPreview, cleanupToken)
		}
		syncMCPApply(t, srv, session, csrf, cleanupToken)
		if raw, err := os.ReadFile(candidate.File); err != nil {
			t.Fatalf("read cleanup candidate file: %v", err)
		} else if strings.Contains(string(raw), candidate.Service) {
			t.Fatalf("cleanup did not remove %q from %s:\n%s", candidate.Service, candidate.File, raw)
		}
		current := mustSyncState(t, srv)
		if len(current.Sync.Targets) != 0 {
			t.Fatalf("empty target apply saved targets = %v", current.Sync.Targets)
		}
		if !syncScopeConfirmedState(current.Sync) {
			t.Fatalf("empty target apply did not record a confirmed scope: %+v", current.Sync)
		}
		apiView := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if !apiView.ScopeConfirmed || apiView.ConfirmedScope == nil || len(apiView.ConfirmedScope.Targets) != 0 {
			t.Fatalf("empty target confirmed scope view = confirmed %v scope=%+v", apiView.ScopeConfirmed, apiView.ConfirmedScope)
		}
	})

	t.Run("empty targets scope-only apply saves empty confirmed scope without writes", func(t *testing.T) {
		state := &syncMCPTestGateway{}
		g := newSyncMCPTestGateway(t, state)
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		_, initialToken := syncMCPPreview(t, srv, session, csrf, map[string]any{
			"targets":      []string{"dsh"},
			"contents":     []string{"mcp"},
			"mcp_mode":     "custom",
			"mcp_services": []string{"magpie-web-search"},
		})
		syncMCPApply(t, srv, session, csrf, initialToken)
		dshPath := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
		before, err := os.ReadFile(dshPath)
		if err != nil {
			t.Fatalf("read DSH config: %v", err)
		}
		preview, token := syncMCPPreview(t, srv, session, csrf, map[string]any{
			"targets":      []string{},
			"contents":     []string{},
			"mcp_mode":     "custom",
			"mcp_services": []string{},
			"mcp_cleanup":  []string{},
		})
		if !preview.ScopeOnly || token == "" {
			t.Fatalf("empty target scope-only preview = %+v token=%q", preview, token)
		}
		syncMCPApply(t, srv, session, csrf, token)
		after, err := os.ReadFile(dshPath)
		if err != nil {
			t.Fatalf("read DSH config after scope-only apply: %v", err)
		}
		if string(after) != string(before) {
			t.Fatalf("empty target scope-only apply changed DSH config:\nbefore=%s\nafter=%s", before, after)
		}
		current := mustSyncState(t, srv)
		if len(current.Sync.Targets) != 0 || !syncScopeConfirmedState(current.Sync) {
			t.Fatalf("empty target scope-only state = %+v confirmed=%v", current.Sync, syncScopeConfirmedState(current.Sync))
		}
	})
}

func TestSyncEmptyTargetReloadContract(t *testing.T) {
	state := &syncMCPTestGateway{}
	g := newSyncMCPTestGateway(t, state)
	srv, _ := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)

	_, initialToken := syncMCPPreview(t, srv, session, csrf, map[string]any{
		"targets":      []string{"dsh", "codex"},
		"contents":     []string{"mcp"},
		"mcp_mode":     "custom",
		"mcp_services": []string{"magpie-web-search", "magpie-image-gen", "magpie-vision"},
	})
	syncMCPApply(t, srv, session, csrf, initialToken)
	_, emptyToken := syncMCPPreview(t, srv, session, csrf, map[string]any{
		"targets":      []string{},
		"contents":     []string{},
		"mcp_mode":     "custom",
		"mcp_services": []string{},
		"mcp_cleanup":  []string{},
	})
	syncMCPApply(t, srv, session, csrf, emptyToken)

	payload := apiJSONCallGet(t, srv, session, "/api/sync")
	if payload["scope_confirmed"] != true {
		t.Fatalf("reload scope_confirmed = %v payload=%v", payload["scope_confirmed"], payload)
	}
	confirmed, ok := payload["confirmed_scope"].(map[string]any)
	if !ok {
		t.Fatalf("reload confirmed_scope = %#v", payload["confirmed_scope"])
	}
	targets, ok := confirmed["targets"].([]any)
	if !ok || len(targets) != 0 {
		t.Fatalf("reload confirmed_scope.targets = %#v, want empty JSON array", confirmed["targets"])
	}
	contents, ok := confirmed["contents"].([]any)
	if !ok || len(contents) != 0 {
		t.Fatalf("reload confirmed_scope.contents = %#v, want empty JSON array", confirmed["contents"])
	}

	page := performRequest(srv, http.MethodGet, "/harness/sync", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("reload page status = %d", page.Code)
	}
	html := page.Body.String()
	if !strings.Contains(html, `data-scope-confirmed="true"`) {
		t.Fatal("reload page missing confirmed scope marker")
	}
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if strings.Contains(html, `data-harness-scope-target="`+tool+`" checked`) {
			t.Fatalf("reload page checked %s target for empty confirmed scope", tool)
		}
	}

	code, previewPayload := syncPreviewCall(t, srv, session, csrf, map[string]any{
		"targets":  []string{},
		"contents": []string{},
	})
	if code != http.StatusBadRequest || previewPayload["error"] != "请至少选择一个工具。" {
		t.Fatalf("reload-like empty preview code=%d payload=%v, want 400 请至少选择一个工具。", code, previewPayload)
	}
}
