package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

const syncTestKey = "sk-synthetic-sync-flow-key"

func startSyncTestEnv(t *testing.T, g *magpieTestGateway, mutate func(*testEnv)) (*Server, *testEnv) {
	t.Helper()
	return startMagpieBEnv(t, g, func(env *testEnv) {
		prev := env.cfg.Env
		env.cfg.Env = func(name string) string {
			switch name {
			case "MAGPIE_BASE_URL":
				return g.target
			case "MAGPIE_API_KEY":
				return syncTestKey
			}
			if prev != nil {
				return prev(name)
			}
			return ""
		}
		env.cfg.Environ = func() []string {
			return []string{"PATH=/usr/bin:/bin", "MAGPIE_BASE_URL=" + g.target, "MAGPIE_API_KEY=" + syncTestKey}
		}
		fakeCodex := filepath.Join(t.TempDir(), "codex")
		script := "#!/bin/sh\ncat <<'JSON'\n{\"models\":[{\"slug\":\"user/current\",\"display_name\":\"User Current\"}]}\nJSON\n"
		if err := os.WriteFile(fakeCodex, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		previousLookPath := env.cfg.LookPath
		env.cfg.LookPath = func(name string) (string, error) {
			if name == "codex" {
				return fakeCodex, nil
			}
			if previousLookPath != nil {
				return previousLookPath(name)
			}
			return "/usr/local/bin/" + name, nil
		}
		if mutate != nil {
			mutate(env)
		}
	})
}

func syncQueryAndRefresh(t *testing.T, srv *Server, session *http.Cookie, csrf string) {
	t.Helper()
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("key query code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("models refresh code=%d payload=%v", code, payload)
	}
}

func syncPreviewCall(t *testing.T, srv *Server, session *http.Cookie, csrf string, body map[string]any) (int, map[string]any) {
	t.Helper()
	return apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/preview", body)
}

func waitSyncOperation(t *testing.T, srv *Server, session *http.Cookie, csrf, id string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/sync/operations/"+id, nil)
		if code != http.StatusOK {
			t.Fatalf("operation status code=%d payload=%v", code, payload)
		}
		if status, _ := payload["status"].(string); status != "running" {
			return payload
		}
		if time.Now().After(deadline) {
			t.Fatalf("operation %s did not finish: %v", id, payload)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

type syncHomeEntry struct {
	Mode    os.FileMode
	Size    int64
	ModTime time.Time
	Raw     []byte
	IsDir   bool
}

func snapshotSyncHome(t *testing.T, root string) map[string]syncHomeEntry {
	t.Helper()
	out := make(map[string]syncHomeEntry)
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		entry := syncHomeEntry{Mode: info.Mode(), Size: info.Size(), ModTime: info.ModTime(), IsDir: info.IsDir()}
		if !info.IsDir() && info.Mode().IsRegular() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			entry.Raw = raw
		}
		out[rel] = entry
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return out
}

func assertSyncHomeUnchanged(t *testing.T, before, after map[string]syncHomeEntry) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("HOME entries changed: before=%d after=%d", len(before), len(after))
	}
	for path, old := range before {
		cur, ok := after[path]
		if !ok {
			t.Fatalf("HOME entry removed: %s", path)
		}
		if old.IsDir != cur.IsDir || old.Mode != cur.Mode || old.Size != cur.Size || !old.ModTime.Equal(cur.ModTime) || string(old.Raw) != string(cur.Raw) {
			t.Fatalf("HOME entry modified: %s", path)
		}
	}
}

func decodeSyncPage(t *testing.T, payload map[string]any) SyncPageView {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var view SyncPageView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func decodeSyncPreview(t *testing.T, payload map[string]any) SyncPreviewResponse {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var response SyncPreviewResponse
	if err := json.Unmarshal(raw, &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func syncBody(targets, contents []string, defaultModel, token string) map[string]any {
	body := map[string]any{"targets": targets, "contents": contents}
	if defaultModel != "" {
		body["default_model"] = defaultModel
	}
	if token != "" {
		body["confirm_token"] = token
	}
	return body
}

func TestSyncPreviewZeroWritesAndApplyFlow(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	requestsBefore := len(g.requestSnapshot())

	view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if !view.Entry.Ready || view.Entry.Blocked || view.Entry.Failure != nil {
		t.Fatalf("entry = %+v", view.Entry)
	}
	if !view.Source.AddressValid || !view.Source.QueryReady || !view.Source.ModelsReady || view.Source.Target != g.target || view.Source.ModelsCount != 1 {
		t.Fatalf("source = %+v", view.Source)
	}
	if view.ScopeConfirmed || view.PendingSync {
		t.Fatalf("fresh view confirmed=%v pending=%v", view.ScopeConfirmed, view.PendingSync)
	}

	before := snapshotSyncHome(t, env.cfg.Home)
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	if strings.Contains(mustJSON(t, payload), syncTestKey) {
		t.Fatal("preview response leaked the API key")
	}
	requestsAfter := g.requestSnapshot()
	if len(requestsAfter) != requestsBefore+1 || requestsAfter[len(requestsAfter)-1].Path != "/v1/models" {
		t.Fatalf("preview gateway requests = %+v, want one /v1/models refetch", requestsAfter)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
	response := decodeSyncPreview(t, payload)
	if response.ConfirmToken == "" || response.Preview == nil || !response.Preview.HasChanges || response.Preview.Changes == 0 {
		t.Fatalf("preview response = %+v", response)
	}
	if len(response.Preview.Targets) != 3 || response.Preview.Source.Target != g.target || response.Preview.TotalFiles == 0 {
		t.Fatalf("preview = %+v", response.Preview)
	}
	for _, target := range response.Preview.Targets {
		if target.Blocked {
			t.Fatalf("target %s blocked: %+v", target.Tool, target.Refusals)
		}
	}

	// Apply without Claude consent: DSH and Codex write, Claude is skipped.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": response.ConfirmToken})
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
	targets, _ := result["targets"].([]any)
	if len(targets) != 3 {
		t.Fatalf("operation result targets = %v", result)
	}
	resultByTool := map[string]map[string]any{}
	for _, raw := range targets {
		item, _ := raw.(map[string]any)
		resultByTool[item["tool"].(string)] = item
	}
	if resultByTool["dsh"]["result"] != "written" || resultByTool["codex"]["result"] != "written" || resultByTool["claude"]["result"] != "skipped" {
		t.Fatalf("operation targets = %v", resultByTool)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")); err != nil {
		t.Fatalf("DSH config not written: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")); err != nil || !strings.Contains(string(raw), "demo/base") || strings.Contains(string(raw), syncTestKey) {
		t.Fatalf("DSH config content unexpected err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.Home, ".claude", "settings.json")); !os.IsNotExist(err) {
		t.Fatalf("Claude settings written without consent: %v", err)
	}
	state := mustSyncState(t, srv)
	if state.Sync.Connection == nil || state.Sync.Connection.Mode != ConnectionModeInherited || DisplayMagpieTarget(state.Sync.Connection.Target) != g.target || !state.Sync.ChangeDefault || state.Sync.DefaultModel != "demo/base" || state.Sync.ConfirmedAt == "" {
		t.Fatalf("state sync = %+v", state.Sync)
	}
	if len(state.Sync.Targets) != 3 || len(state.Sync.Contents) != 2 {
		t.Fatalf("state sync selection = %+v", state.Sync)
	}
	if state.LastSync == nil || state.LastSync.Pending || state.LastSync.Status != "partial" || len(state.LastSync.Items) != 3 {
		t.Fatalf("state last sync = %+v", state.LastSync)
	}
	if state.LastSync.Items[2].Tool != "claude" || state.LastSync.Items[2].Result != "skipped" {
		t.Fatalf("state claude item = %+v", state.LastSync.Items[2])
	}
	rawState := readSyncStateRaw(t, env.cfg.StateFile)
	if strings.Contains(rawState, syncTestKey) || strings.Contains(rawState, "key_hash") || strings.Contains(rawState, "keyHash") {
		t.Fatal("state.json leaked key material")
	}
	view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if !view.ScopeConfirmed || view.ConfirmedScope == nil || view.LastSync == nil || view.LastSync.Status != "partial" || view.Entry.GoSync {
		t.Fatalf("view after apply = %+v", view)
	}

	// Confirm Claude scope with consent: Claude writes, DSH/Codex are unchanged.
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("second preview code=%d payload=%v", code, payload)
	}
	response = decodeSyncPreview(t, payload)
	if response.ConfirmToken == "" {
		t.Fatalf("second preview missing token: %+v", response)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": response.ConfirmToken, "claude_consent": true})
	if code != http.StatusOK {
		t.Fatalf("second apply code=%d payload=%v", code, payload)
	}
	opID, _ = payload["operation_id"].(string)
	op = waitSyncOperation(t, srv, session, csrf, opID)
	result, _ = op["result"].(map[string]any)
	targets, _ = result["targets"].([]any)
	resultByTool = map[string]map[string]any{}
	for _, raw := range targets {
		item, _ := raw.(map[string]any)
		resultByTool[item["tool"].(string)] = item
	}
	if resultByTool["dsh"]["result"] != "unchanged" || resultByTool["codex"]["result"] != "unchanged" || resultByTool["claude"]["result"] != "written" {
		t.Fatalf("second operation targets = %v", resultByTool)
	}
	claudeRaw, err := os.ReadFile(filepath.Join(env.cfg.Home, ".claude", "settings.json"))
	if err != nil || !strings.Contains(string(claudeRaw), syncTestKey) {
		t.Fatalf("Claude settings missing key err=%v", err)
	}
	var claudeSettings struct {
		ModelPicker struct {
			Options []struct {
				Model       string `json:"model"`
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
			ReplaceBuiltInOptions bool `json:"replaceBuiltInOptions"`
		} `json:"modelPicker"`
	}
	if err := json.Unmarshal(claudeRaw, &claudeSettings); err != nil {
		t.Fatalf("parse Claude settings: %v", err)
	}
	if len(claudeSettings.ModelPicker.Options) != 1 || !claudeSettings.ModelPicker.ReplaceBuiltInOptions {
		t.Fatalf("Claude modelPicker = %+v", claudeSettings.ModelPicker)
	}
	option := claudeSettings.ModelPicker.Options[0]
	if option.Model != "demo/base" || option.Label != "基础模型" || option.Description != "via Magpie" {
		t.Fatalf("Claude modelPicker option = %+v", option)
	}
	if strings.Contains(string(claudeRaw), "behavesAs") {
		t.Fatalf("Claude settings unexpectedly contain behavesAs: %s", claudeRaw)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.Home, ".claude.json")); err != nil {
		t.Fatalf("Claude MCP config not written: %v", err)
	}

	// Repeating the same scope is a no-op: no token and no file mtime change.
	before = snapshotSyncHome(t, env.cfg.Home)
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("repeat preview code=%d payload=%v", code, payload)
	}
	response = decodeSyncPreview(t, payload)
	if response.ConfirmToken != "" || response.Preview == nil || response.Preview.HasChanges || response.Preview.Changes != 0 {
		t.Fatalf("repeat preview = %+v", response)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mustSyncState(t *testing.T, srv *Server) State {
	t.Helper()
	state, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatalf("state snapshot: %v", err)
	}
	return state
}

func readSyncStateRaw(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	return string(raw)
}

func TestSyncPreviewRecheckTokenAndStaleApply(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	selection := syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", "")
	code, payload := syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	first := decodeSyncPreview(t, payload)
	if first.ConfirmToken == "" {
		t.Fatal("missing first token")
	}
	before := snapshotSyncHome(t, env.cfg.Home)

	// Recheck with the same token and unchanged files returns unchanged: true.
	recheckBody := syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", first.ConfirmToken)
	code, payload = syncPreviewCall(t, srv, session, csrf, recheckBody)
	if code != http.StatusOK {
		t.Fatalf("recheck code=%d payload=%v", code, payload)
	}
	recheck := decodeSyncPreview(t, payload)
	if !recheck.Unchanged || recheck.ConfirmToken == "" || recheck.ConfirmToken == first.ConfirmToken || recheck.Message != "" || recheck.Preview == nil {
		t.Fatalf("recheck = %+v", recheck)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))

	// Changing a target file invalidates the preview; the recheck returns a new preview/token.
	recheckBody["confirm_token"] = recheck.ConfirmToken
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	if err := os.MkdirAll(filepath.Dir(dshPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dshPath, []byte("providers: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, payload = syncPreviewCall(t, srv, session, csrf, recheckBody)
	if code != http.StatusOK {
		t.Fatalf("changed recheck code=%d payload=%v", code, payload)
	}
	changed := decodeSyncPreview(t, payload)
	if changed.Unchanged || changed.ConfirmToken == "" || changed.ConfirmToken == first.ConfirmToken || changed.ConfirmToken == recheck.ConfirmToken || changed.Message != "来源或文件有变化，已重新预览，请核对。" || changed.Preview == nil {
		t.Fatalf("changed recheck = %+v", changed)
	}
	// Old token is no longer usable, and the changed reply made no writes.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": first.ConfirmToken, "claude_consent": true})
	if code != http.StatusForbidden || payload["code"] != "confirm_invalid" || payload["error"] != "确认已失效，请重新预览。" {
		t.Fatalf("old token apply code=%d payload=%v, want 403 confirm_invalid", code, payload)
	}
	if raw, _ := os.ReadFile(dshPath); string(raw) != "providers: {}\n" {
		t.Fatalf("apply with old token wrote files: %q", raw)
	}

	// A token whose preview fingerprint is stale at apply is rejected with 409 and zero writes.
	code, payload = syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusOK {
		t.Fatalf("fresh preview code=%d payload=%v", code, payload)
	}
	fresh := decodeSyncPreview(t, payload)
	if fresh.ConfirmToken == "" {
		t.Fatal("missing fresh token")
	}
	if err := os.WriteFile(dshPath, []byte("providers: {changed: true}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	beforeApply := snapshotSyncHome(t, env.cfg.Home)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": fresh.ConfirmToken})
	if code != http.StatusConflict || payload["code"] != "sync_changed" || payload["error"] != "来源或文件有变化，请重新预览。" {
		t.Fatalf("stale apply code=%d payload=%v, want 409 sync_changed", code, payload)
	}
	assertSyncHomeUnchanged(t, beforeApply, snapshotSyncHome(t, env.cfg.Home))
	if state := mustSyncState(t, srv); state.LastSync != nil {
		t.Fatalf("stale apply wrote state: %+v", state.LastSync)
	}
}

func TestSyncRecheckRotatesTokenWithFreshTTL(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	selection := syncBody([]string{"dsh"}, []string{"mcp"}, "", "")
	code, payload := syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	first := decodeSyncPreview(t, payload)
	if first.ConfirmToken == "" {
		t.Fatal("missing first token")
	}
	env.clock.Advance(4 * time.Minute)
	recheckBody := syncBody([]string{"dsh"}, []string{"mcp"}, "", first.ConfirmToken)
	code, payload = syncPreviewCall(t, srv, session, csrf, recheckBody)
	if code != http.StatusOK {
		t.Fatalf("recheck code=%d payload=%v", code, payload)
	}
	recheck := decodeSyncPreview(t, payload)
	if !recheck.Unchanged || recheck.ConfirmToken == "" || recheck.ConfirmToken == first.ConfirmToken {
		t.Fatalf("recheck did not rotate token: %+v", recheck)
	}
	// The previous token is canceled, not merely expired.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": first.ConfirmToken})
	if code != http.StatusForbidden || payload["code"] != "confirm_invalid" {
		t.Fatalf("old token after recheck code=%d payload=%v, want 403 confirm_invalid", code, payload)
	}
	// The rotated token has a fresh 5 minute lifetime from the recheck.
	env.clock.Advance(2 * time.Minute)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": recheck.ConfirmToken})
	if code != http.StatusOK {
		t.Fatalf("rotated token apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
}

func TestSyncApplyTokenRulesConflictConsentAndSessionIsolation(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	selection := syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", "")
	code, payload := syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	token := decodeSyncPreview(t, payload).ConfirmToken
	if token == "" {
		t.Fatal("missing token")
	}

	// Another write operation blocks apply with the exact conflict message; token remains usable.
	release, err := srv.runtime.beginWrite()
	if err != nil {
		t.Fatalf("beginWrite: %v", err)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	release()
	if code != http.StatusConflict || payload["code"] != "operation_conflict" || payload["error"] != "另一个操作正在进行，请稍后重试。" {
		t.Fatalf("conflict apply code=%d payload=%v", code, payload)
	}

	// Another session cannot use the token.
	otherSession, otherCSRF := newBAPISession(t, srv)
	code, payload = apiJSONCall(t, srv, otherSession, otherCSRF, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusForbidden || payload["code"] != "confirm_invalid" || payload["error"] != "确认已失效，请重新预览。" {
		t.Fatalf("other session apply code=%d payload=%v, want 403 confirm_invalid", code, payload)
	}

	// Simulate a write in progress to check operation session isolation and pending state.
	renameStarted := make(chan struct{})
	renameRelease := make(chan struct{})
	var hookOnce sync.Once
	srv.runtime.syncFileRename = func(oldPath, newPath string) error {
		hookOnce.Do(func() {
			close(renameStarted)
			<-renameRelease
		})
		return os.Rename(oldPath, newPath)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token, "claude_consent": true})
	if code != http.StatusOK {
		t.Fatalf("apply start code=%d payload=%v", code, payload)
	}
	opID, _ := payload["operation_id"].(string)
	if opID == "" {
		t.Fatal("missing operation id")
	}
	select {
	case <-renameStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("apply did not reach file rename")
	}
	pendingState := mustSyncState(t, srv)
	if pendingState.LastSync == nil || pendingState.LastSync.Status != "pending" || !pendingState.LastSync.Pending {
		t.Fatalf("pending last sync = %+v", pendingState.LastSync)
	}
	if pendingState.LastSync.Items == nil || len(pendingState.LastSync.Items) != 3 || pendingState.LastSync.Items[0].Result != "pending" {
		t.Fatalf("pending items = %+v", pendingState.LastSync.Items)
	}
	if pendingState.Sync.Connection == nil || pendingState.Sync.ConfirmedAt == "" {
		t.Fatalf("pending confirmed scope = %+v", pendingState.Sync)
	}
	// Same session can read the running operation; another session cannot.
	code, running := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/sync/operations/"+opID, nil)
	if code != http.StatusOK || running["status"] != "running" || running["kind"] != "sync" {
		t.Fatalf("running operation code=%d payload=%v", code, running)
	}
	code, _ = apiJSONCall(t, srv, otherSession, otherCSRF, http.MethodGet, "/api/sync/operations/"+opID, nil)
	if code != http.StatusNotFound {
		t.Fatalf("other session operation code=%d, want 404", code)
	}
	// A second apply with the same token is rejected while the first is running.
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusForbidden && code != http.StatusConflict {
		t.Fatalf("token reuse while running code=%d", code)
	}
	close(renameRelease)
	op := waitSyncOperation(t, srv, session, csrf, opID)
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
	if state := mustSyncState(t, srv); state.LastSync == nil || state.LastSync.Status == "pending" || state.LastSync.Pending {
		t.Fatalf("final last sync = %+v", state.LastSync)
	}
	// Reusing the consumed token is forbidden.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusForbidden || payload["code"] != "confirm_invalid" || payload["error"] != "确认已失效，请重新预览。" {
		t.Fatalf("token reuse code=%d payload=%v, want 403 confirm_invalid", code, payload)
	}

	// Claude-only selection without consent never writes Claude files.
	claudeSettings := filepath.Join(env.cfg.Home, ".claude", "settings.json")
	_ = os.Remove(claudeSettings)
	_ = os.Remove(filepath.Join(env.cfg.Home, ".claude.json"))
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"claude"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("claude preview code=%d payload=%v", code, payload)
	}
	claudeToken := decodeSyncPreview(t, payload).ConfirmToken
	if claudeToken == "" {
		t.Fatal("missing claude token")
	}
	before := snapshotSyncHome(t, env.cfg.Home)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": claudeToken})
	if code != http.StatusOK {
		t.Fatalf("claude apply code=%d payload=%v", code, payload)
	}
	op = waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	result, _ := op["result"].(map[string]any)
	targets, _ := result["targets"].([]any)
	if len(targets) != 1 || targets[0].(map[string]any)["result"] != "skipped" {
		t.Fatalf("claude-only no consent result = %v", result)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))

	// Expired tokens are stale (409).
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"claude"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("expiring preview code=%d payload=%v", code, payload)
	}
	expiringToken := decodeSyncPreview(t, payload).ConfirmToken
	env.clock.Advance(6 * time.Minute)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": expiringToken})
	if code != http.StatusConflict || payload["code"] != "confirm_expired" || payload["error"] != "确认已过期，请重新预览。" {
		t.Fatalf("expired apply code=%d payload=%v, want 409 confirm_expired", code, payload)
	}
	// A preview carrying the expired token reports confirm_expired as well.
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"claude"}, []string{"models", "mcp"}, "demo/base", expiringToken))
	if code != http.StatusConflict || payload["code"] != "confirm_expired" || payload["error"] != "确认已过期，请重新预览。" {
		t.Fatalf("expired preview code=%d payload=%v, want 409 confirm_expired", code, payload)
	}
	// Unknown tokens are invalid, not expired.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": "unknown-token"})
	if code != http.StatusForbidden || payload["code"] != "confirm_invalid" || payload["error"] != "确认已失效，请重新预览。" {
		t.Fatalf("unknown token apply code=%d payload=%v, want 403 confirm_invalid", code, payload)
	}
	// An empty token is invalid.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": ""})
	if code != http.StatusForbidden || payload["code"] != "confirm_invalid" || payload["error"] != "确认已失效，请重新预览。" {
		t.Fatalf("empty token apply code=%d payload=%v, want 403 confirm_invalid", code, payload)
	}
}

func TestSyncEntryBlocksAndValidation(t *testing.T) {
	t.Run("no key", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, func(env *testEnv) {
			env.cfg.Env = func(name string) string {
				if name == "MAGPIE_BASE_URL" {
					return g.target
				}
				return ""
			}
		})
		session, csrf := newBAPISession(t, srv)
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.Entry.Ready || view.Entry.GoSync || view.Entry.Failure == nil || view.Source.KeyConfigured {
			t.Fatalf("no key view = %+v", view)
		}
		before := snapshotSyncHome(t, env.cfg.Home)
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusConflict || payload["failure"] == nil {
			t.Fatalf("no key preview code=%d payload=%v", code, payload)
		}
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
		if len(g.requestSnapshot()) != 0 {
			t.Fatal("preview contacted gateway")
		}
	})

	t.Run("no query yet shows go sync but preview blocked", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.Entry.Ready || !view.Entry.GoSync || view.Entry.Failure == nil || view.Entry.Failure.Class != "尚未查询" {
			t.Fatalf("no query view = %+v", view)
		}
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusConflict || payload["failure"] == nil {
			t.Fatalf("no query preview code=%d payload=%v", code, payload)
		}
	})

	t.Run("mcp only does not require models snapshot", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK || payload["ok"] != true {
			t.Fatalf("query code=%d payload=%v", code, payload)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if !view.Entry.Ready || view.Source.ModelsReady || !view.Entry.GoSync {
			t.Fatalf("mcp-only entry = %+v source=%+v", view.Entry, view.Source)
		}
		before := snapshotSyncHome(t, env.cfg.Home)
		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("mcp-only preview code=%d payload=%v", code, payload)
		}
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
		if len(g.requestSnapshot()) != 1 {
			t.Fatalf("mcp-only preview gateway requests = %d, want 1", len(g.requestSnapshot()))
		}
		// Selecting models refetches the gateway model list during preview.
		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"models"}, "demo/base", ""))
		if code != http.StatusOK || payload["confirm_token"] == nil {
			t.Fatalf("models preview after refetch code=%d payload=%v", code, payload)
		}
		if got := len(g.requestSnapshot()); got != 2 {
			t.Fatalf("models preview gateway requests = %d, want 2", got)
		}
		// Invalid selections are 400.
		for _, body := range []map[string]any{
			{"targets": []string{}, "contents": []string{"mcp"}},
			{"targets": []string{"unknown"}, "contents": []string{"mcp"}},
			{"targets": []string{"dsh"}, "contents": []string{}},
			{"targets": []string{"dsh"}, "contents": []string{"unknown"}},
			{"targets": []string{"dsh"}, "contents": []string{"mcp"}, "default_model": "demo/base"},
		} {
			code, _ = syncPreviewCall(t, srv, session, csrf, body)
			if code != http.StatusBadRequest {
				t.Fatalf("invalid selection %v code=%d, want 400", body, code)
			}
		}
	})

	t.Run("readonly key", func(t *testing.T) {
		readonlyQuery := strings.Replace(magpieTestQueryBody, `"readOnly":false`, `"readOnly":true`, 1)
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(readonlyQuery, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK || payload["ok"] != true {
			t.Fatalf("query code=%d payload=%v", code, payload)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.Entry.Ready || view.Entry.GoSync || !view.Entry.KeyReadOnly || view.Entry.Failure == nil || view.Entry.Failure.Class != "只读密钥" {
			t.Fatalf("readonly view = %+v", view)
		}
		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusConflict || payload["failure"] == nil {
			t.Fatalf("readonly preview code=%d payload=%v", code, payload)
		}
	})

	t.Run("runtime lock busy", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		srv.runtime.lockErr = ErrRuntimeLockBusy
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.Entry.Ready || view.Entry.GoSync || view.Entry.Failure == nil || view.Entry.Failure.Class != "运行锁占用" {
			t.Fatalf("lock busy view = %+v", view)
		}
		if !strings.Contains(view.Entry.Failure.Reason, "不能同步工具配置") || view.Entry.Failure.NextStep != "请等待另一个入口结束后重启服务。" {
			t.Fatalf("lock busy failure = %+v", view.Entry.Failure)
		}
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusConflict || payload["failure"] == nil {
			t.Fatalf("lock busy preview code=%d payload=%v", code, payload)
		}
	})

	t.Run("invalid default model", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"models"}, "missing/model", ""))
		if code != http.StatusBadRequest {
			t.Fatalf("invalid default model code=%d payload=%v", code, payload)
		}
	})

	t.Run("blocked tool does not block others", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		if err := os.MkdirAll(filepath.Join(env.cfg.Home, ".claude"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(env.cfg.Home, ".claude", "settings.json"), []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", ""))
		if code != http.StatusOK {
			t.Fatalf("blocked preview code=%d payload=%v", code, payload)
		}
		preview := decodeSyncPreview(t, payload)
		byTool := map[string]render.TargetPlan{}
		for _, target := range preview.Preview.Targets {
			byTool[target.Tool] = target
		}
		if !byTool["claude"].Blocked || byTool["claude"].BlockedClass != string(render.RefusalParse) {
			t.Fatalf("claude plan = %+v", byTool["claude"])
		}
		if byTool["dsh"].Blocked || byTool["codex"].Blocked {
			t.Fatalf("other tools blocked: %+v %+v", byTool["dsh"], byTool["codex"])
		}
		if preview.ConfirmToken == "" {
			t.Fatal("expected token when other tools change")
		}
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": preview.ConfirmToken, "claude_consent": true})
		if code != http.StatusOK {
			t.Fatalf("blocked apply code=%d payload=%v", code, payload)
		}
		op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
		result, _ := op["result"].(map[string]any)
		targets, _ := result["targets"].([]any)
		results := map[string]string{}
		for _, raw := range targets {
			item := raw.(map[string]any)
			results[item["tool"].(string)] = item["result"].(string)
		}
		if results["dsh"] != "written" || results["codex"] != "written" || results["claude"] != "blocked" {
			t.Fatalf("blocked apply results = %v", results)
		}
		raw, _ := os.ReadFile(filepath.Join(env.cfg.Home, ".claude", "settings.json"))
		if string(raw) != "{broken" {
			t.Fatalf("blocked Claude file changed: %q", raw)
		}
	})
}

func TestSyncPendingDerivedFromConnectionBinding(t *testing.T) {
	t.Run("inherited key change is not pending while target change is", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		baseURL := g.target
		key := syncTestKey
		srv, _ := startSyncTestEnv(t, g, func(env *testEnv) {
			env.cfg.Env = func(name string) string {
				switch name {
				case "MAGPIE_BASE_URL":
					return baseURL
				case "MAGPIE_API_KEY":
					return key
				}
				return ""
			}
			env.cfg.Environ = func() []string {
				return []string{"PATH=/usr/bin:/bin", "MAGPIE_BASE_URL=" + baseURL, "MAGPIE_API_KEY=" + key}
			}
		})
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": decodeSyncPreview(t, payload).ConfirmToken})
		if code != http.StatusOK {
			t.Fatalf("apply code=%d payload=%v", code, payload)
		}
		waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.PendingSync || view.PendingSyncText != "" || !view.ScopeConfirmed {
			t.Fatalf("confirmed view pending=%v text=%q confirmed=%v", view.PendingSync, view.PendingSyncText, view.ScopeConfirmed)
		}
		requestsBefore := len(g.requestSnapshot())
		key = "sk-synthetic-changed-inherited-key"
		view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.PendingSync || view.PendingSyncText != "" {
			t.Fatalf("inherited key change marked pending: %+v", view)
		}
		if len(g.requestSnapshot()) != requestsBefore {
			t.Fatal("GET /api/sync contacted the Magpie gateway")
		}
		baseURL = "https://other.example"
		view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if !view.PendingSync || view.PendingSyncText != "待同步" || !view.ScopeConfirmed ||
			view.ConfirmedScope == nil || view.ConfirmedScope.Connection == nil ||
			DisplayMagpieTarget(view.ConfirmedScope.Connection.Target) != g.target {
			t.Fatalf("supported inherited target change view = %+v scope=%+v", view, view.ConfirmedScope)
		}
		if len(g.requestSnapshot()) != requestsBefore {
			t.Fatal("pending view contacted the Magpie gateway")
		}
	})

	t.Run("takeover key rotation preserves scope while target and mode changes mark pending", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, func(env *testEnv) {
			env.cfg.AllowedTargets = []string{g.target, "https://other.example"}
		})
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": syncTestKey,
		})
		if code != http.StatusOK {
			t.Fatalf("save code=%d payload=%v", code, payload)
		}
		syncQueryAndRefresh(t, srv, session, csrf)
		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": decodeSyncPreview(t, payload).ConfirmToken})
		if code != http.StatusOK {
			t.Fatalf("apply code=%d payload=%v", code, payload)
		}
		waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.PendingSync || view.ConfirmedScope == nil || view.ConfirmedScope.Connection == nil ||
			view.ConfirmedScope.Connection.Mode != ConnectionModeTakeover || view.ConfirmedScope.Connection.CredentialVersion <= 0 {
			t.Fatalf("takeover confirmed view = %+v scope=%+v", view, view.ConfirmedScope)
		}
		confirmedVersion := view.ConfirmedScope.Connection.CredentialVersion

		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-second-takeover-key",
		})
		if code != http.StatusOK {
			t.Fatalf("second save code=%d payload=%v", code, payload)
		}
		rotatedVersion := mustSyncState(t, srv).Connections.Magpie.Saved.CredentialVersion
		if rotatedVersion <= confirmedVersion {
			t.Fatalf("credential version did not advance: before=%d after=%d", confirmedVersion, rotatedVersion)
		}
		state := mustSyncState(t, srv)
		binding, ok := state.Sync.ToolBindings["dsh"]
		if !ok || binding.Mode != ConnectionModeTakeover || binding.Target != state.Connections.Magpie.Saved.Target ||
			binding.CredentialVersion != rotatedVersion {
			t.Fatalf("same-target rotation binding = %+v ok=%v", binding, ok)
		}
		// Same-target key rotation keeps the confirmed scope and verified
		// address binding: the key is fetched per task start, so the page must
		// not ask for a resync just because the credential version advanced.
		view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.PendingSync || view.PendingSyncText != "" || view.ConfirmedScope == nil || view.ConfirmedScope.Connection == nil ||
			view.ConfirmedScope.Connection.CredentialVersion != rotatedVersion {
			t.Fatalf("credential version change view = %+v scope=%+v", view, view.ConfirmedScope)
		}

		code, previewPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{
			"target": "https://other.example",
		})
		if code != http.StatusOK {
			t.Fatalf("target change preview code=%d payload=%v", code, previewPayload)
		}
		addressToken, _ := previewPayload["confirm_token"].(string)
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": "https://other.example", "api_key": "sk-synthetic-third-takeover-key", "confirm_token": addressToken,
		})
		if code != http.StatusOK {
			t.Fatalf("third save code=%d payload=%v", code, payload)
		}
		view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if !view.PendingSync || DisplayMagpieTarget(view.ConfirmedScope.Connection.Target) != g.target {
			t.Fatalf("target change view = %+v scope=%+v", view, view.ConfirmedScope)
		}

		_, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
		clearToken, _ := confirm["confirm_token"].(string)
		code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": clearToken})
		if code != http.StatusOK {
			t.Fatalf("clear code=%d", code)
		}
		view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if !view.PendingSync || view.ConfirmedScope.Connection.Mode != ConnectionModeTakeover {
			t.Fatalf("mode change view = %+v scope=%+v", view, view.ConfirmedScope)
		}
	})
}

func TestSyncTaskKeyStatusIgnoresProcessEnvKey(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	envKey := syncTestKey
	srv, env := startSyncTestEnv(t, g, func(env *testEnv) {
		// cfg.Env is the runtime-manager's effective inherited configuration;
		// cfg.Environ is the process environment handed to the daemon. Only the
		// latter changes here, proving key availability no longer compares that
		// process environment with the key in use.
		env.cfg.Environ = func() []string {
			entries := []string{"PATH=/usr/bin:/bin", "MAGPIE_BASE_URL=" + g.target}
			if envKey != "" {
				entries = append(entries, "MAGPIE_API_KEY="+envKey)
			}
			return entries
		}
	})
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	previewKeyStatus := func(want string) {
		t.Helper()
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		raw := mustJSON(t, payload)
		for _, secret := range []string{syncTestKey, envKey} {
			if secret != "" && strings.Contains(raw, secret) {
				t.Fatalf("preview response leaked key material")
			}
		}
		preview := decodeSyncPreview(t, payload)
		if preview.Preview == nil || preview.Preview.KeyStatus != want {
			t.Fatalf("preview key_status = %+v, want %q", preview.Preview, want)
		}
		for _, target := range preview.Preview.Targets {
			switch target.Tool {
			case "dsh", "codex":
				if target.KeyStatus != want {
					t.Fatalf("%s key_status = %q, want %q", target.Tool, target.KeyStatus, want)
				}
			case "claude":
				if target.KeyStatus != "" {
					t.Fatalf("claude key_status = %q, want empty", target.KeyStatus)
				}
			}
		}
	}
	// Key availability now comes from verified tool addresses, never from
	// comparing the runtime-manager process environment with the key in use.
	previewKeyStatus(ToolKeyStatusVerificationRequired)
	envKey = ""
	previewKeyStatus(ToolKeyStatusVerificationRequired)
	envKey = "sk-synthetic-mismatched-env-key"
	previewKeyStatus(ToolKeyStatusVerificationRequired)

	// An MCP-only write leaves the model address pointing at the old gateway,
	// so both task tools stay blocked even though the write itself succeeded.
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"mcp"}, "", ""))
	if code != http.StatusOK {
		t.Fatalf("apply preview code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
		"confirm_token": decodeSyncPreview(t, payload).ConfirmToken, "claude_consent": true,
	})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	opID := payload["operation_id"].(string)
	op := waitSyncOperation(t, srv, session, csrf, opID)
	rawOp := mustJSON(t, op)
	rawState := readSyncStateRaw(t, env.cfg.StateFile)
	for _, text := range []string{rawOp, rawState} {
		if strings.Contains(text, syncTestKey) || strings.Contains(text, envKey) {
			t.Fatal("operation or state leaked key material")
		}
	}
	result, _ := op["result"].(map[string]any)
	targets, _ := result["targets"].([]any)
	seen := map[string]string{}
	for _, raw := range targets {
		item := raw.(map[string]any)
		tool, _ := item["tool"].(string)
		keyStatus, _ := item["key_status"].(string)
		seen[tool] = keyStatus
		if tool != "claude" && keyStatus != ToolKeyStatusBlocked {
			t.Fatalf("operation item %v = %v, want blocked", tool, item)
		}
	}
	if seen["claude"] != "" {
		t.Fatalf("claude key status = %q, want empty", seen["claude"])
	}
	state := mustSyncState(t, srv)
	if state.LastSync == nil || len(state.LastSync.Items) != 3 {
		t.Fatalf("state last sync = %+v", state.LastSync)
	}
	for _, item := range state.LastSync.Items {
		switch item.Tool {
		case "dsh", "codex":
			if item.KeyStatus != ToolKeyStatusBlocked || !strings.Contains(item.KeyDetail, "模型") {
				t.Fatalf("state item %+v", item)
			}
		case "claude":
			if item.KeyStatus != "" {
				t.Fatalf("state claude item %+v", item)
			}
		}
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	for _, keyView := range view.KeyAvailability {
		if keyView.Status != ToolKeyStatusBlocked {
			t.Fatalf("key availability after stale-model MCP sync = %+v", view.KeyAvailability)
		}
	}

	// Full model+MCP sync verifies both addresses and makes the key available
	// without any dependency on the process environment key value.
	envKey = syncTestKey
	syncQueryAndRefresh(t, srv, session, csrf)
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("full preview code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
		"confirm_token": decodeSyncPreview(t, payload).ConfirmToken,
	})
	if code != http.StatusOK {
		t.Fatalf("full apply code=%d payload=%v", code, payload)
	}
	op = waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	result, _ = op["result"].(map[string]any)
	targets, _ = result["targets"].([]any)
	for _, raw := range targets {
		item := raw.(map[string]any)
		if item["key_status"] != ToolKeyStatusAvailable {
			t.Fatalf("full sync item = %v", item)
		}
	}
	view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	for _, keyView := range view.KeyAvailability {
		if keyView.Status != ToolKeyStatusAvailable {
			t.Fatalf("key availability after full sync = %+v", view.KeyAvailability)
		}
	}
	envKey = "sk-synthetic-another-env-key"
	view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	for _, keyView := range view.KeyAvailability {
		if keyView.Status != ToolKeyStatusAvailable {
			t.Fatalf("env key change altered key availability = %+v", view.KeyAvailability)
		}
	}
	if raw := readSyncStateRaw(t, env.cfg.StateFile); strings.Contains(raw, envKey) {
		t.Fatal("state leaked rotated env key")
	}
}

func TestSyncPreviewDoesNotExposeOriginalFileContents(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	const sentinel = "sentinel-original-file-text-7f3a9c"
	const oldToken = "sk-synthetic-old-claude-token"
	settingsPath := filepath.Join(env.cfg.Home, ".claude", "settings.json")
	original := `{"env":{"ANTHROPIC_BASE_URL":"https://old.example","ANTHROPIC_AUTH_TOKEN":"` + oldToken + `","CUSTOM_SETTING":"` + sentinel + `"},"permissions":{"allow":["` + sentinel + `"]}}`
	if err := os.WriteFile(settingsPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	rawPreview := mustJSON(t, payload)
	if strings.Contains(rawPreview, sentinel) || strings.Contains(rawPreview, oldToken) || strings.Contains(rawPreview, syncTestKey) {
		t.Fatal("preview response exposed file original text or credentials")
	}
	preview := decodeSyncPreview(t, payload)
	var claudeSettings *render.FilePlan
	foundGatewayRow := false
	foundSecretRow := false
	for _, target := range preview.Preview.Targets {
		for fileIndex := range target.Files {
			file := &target.Files[fileIndex]
			if file.Path == settingsPath {
				claudeSettings = file
			}
			for _, row := range file.Rows {
				if (row.Old != "" || row.New != "") && !strings.Contains(row.Label, "网关地址") {
					t.Fatalf("non-gateway row carried values: %+v", row)
				}
				if row.Secret {
					foundSecretRow = true
					if row.EnvRef != "" && row.EnvRef != render.APIKeyEnv {
						t.Fatalf("secret row env ref = %+v", row)
					}
					if row.Old != "" || row.New != "" {
						t.Fatalf("secret row carried values: %+v", row)
					}
				}
				if strings.Contains(row.Label, "网关地址") && row.Old == "https://old.example" && row.New == g.target {
					foundGatewayRow = true
				}
			}
		}
	}
	if claudeSettings == nil {
		t.Fatalf("Claude settings file missing from preview: %+v", preview.Preview.Targets)
	}
	if !foundGatewayRow {
		t.Fatalf("missing gateway old/new row in Claude settings: %+v", *claudeSettings)
	}
	if !foundSecretRow {
		t.Fatalf("missing secret row in Claude settings: %+v", *claudeSettings)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
		"confirm_token": preview.ConfirmToken, "claude_consent": true,
	})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	for _, text := range []string{mustJSON(t, op), readSyncStateRaw(t, env.cfg.StateFile)} {
		if strings.Contains(text, sentinel) || strings.Contains(text, oldToken) || strings.Contains(text, syncTestKey) {
			t.Fatal("operation or state exposed file original text or credentials")
		}
	}
	after, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), sentinel) || !strings.Contains(string(after), syncTestKey) || strings.Contains(string(after), oldToken) {
		t.Fatalf("Claude settings after apply = %s", after)
	}
}

func TestSyncApplyBlockedAfterPreview(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	token := decodeSyncPreview(t, payload).ConfirmToken
	if token == "" {
		t.Fatal("missing token")
	}
	before := snapshotSyncHome(t, env.cfg.Home)
	srv.runtime.lockErr = ErrRuntimeLockBusy
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusConflict {
		t.Fatalf("blocked apply code=%d payload=%v", code, payload)
	}
	failure, _ := payload["failure"].(map[string]any)
	if failure == nil || failure["class"] != "运行锁占用" ||
		!strings.Contains(failure["reason"].(string), "不能同步工具配置") ||
		strings.Contains(failure["reason"].(string), "发起 Magpie 查询或刷新") ||
		failure["next_step"] != "请等待另一个入口结束后重启服务。" {
		t.Fatalf("blocked apply failure = %v", payload)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
	state := mustSyncState(t, srv)
	if state.LastSync != nil || state.Sync.Connection != nil || state.Sync.ConfirmedAt != "" {
		t.Fatalf("blocked apply changed state: sync=%+v last=%+v", state.Sync, state.LastSync)
	}
	// The blocked apply did not consume the token once the blocker clears.
	srv.runtime.lockErr = nil
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("unblocked apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
}

func TestSyncConfirmCancel(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	token := decodeSyncPreview(t, payload).ConfirmToken
	if token == "" {
		t.Fatal("missing token")
	}
	otherSession, otherCSRF := newBAPISession(t, srv)
	code, payload = apiJSONCall(t, srv, otherSession, otherCSRF, http.MethodPost, "/api/sync/confirm/cancel", map[string]any{"confirm_token": token})
	if code != http.StatusOK || payload["cancelled"] != false {
		t.Fatalf("other session cancel code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/confirm/cancel", map[string]any{"confirm_token": token})
	if code != http.StatusOK || payload["cancelled"] != true {
		t.Fatalf("cancel code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/confirm/cancel", map[string]any{"confirm_token": token})
	if code != http.StatusOK || payload["cancelled"] != false {
		t.Fatalf("second cancel code=%d payload=%v", code, payload)
	}
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusForbidden {
		t.Fatalf("apply after cancel code=%d, want 403", code)
	}
	code, _ = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", token))
	if code != http.StatusForbidden {
		t.Fatalf("preview after cancel code=%d, want 403", code)
	}
}
