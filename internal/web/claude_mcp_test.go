package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fetchSyncPageView(t *testing.T, srv *Server, session *http.Cookie) SyncPageView {
	t.Helper()
	return decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
}

func assertClaudeMCPView(t *testing.T, view SyncPageView, wantLost bool) {
	t.Helper()
	if view.ClaudeMCP == nil {
		t.Fatal("page view missing claude_mcp")
	}
	if view.Source.ClaudeMCP == nil {
		t.Fatal("source view missing claude_mcp")
	}
	if view.ClaudeMCP.Lost != wantLost || view.Source.ClaudeMCP.Lost != wantLost {
		t.Fatalf("claude_mcp lost=%v source.lost=%v, want %v (view=%+v)", view.ClaudeMCP.Lost, view.Source.ClaudeMCP.Lost, wantLost, view.ClaudeMCP)
	}
	if wantLost {
		if view.ClaudeMCP.Message != claudeMCPLostMessage || view.Source.ClaudeMCP.Message != claudeMCPLostMessage ||
			view.ClaudeMCP.NextStep != claudeMCPLostNextStep || view.Source.ClaudeMCP.NextStep != claudeMCPLostNextStep ||
			view.ClaudeMCP.Action != SyncReconcileActionPreview || view.Source.ClaudeMCP.Action != SyncReconcileActionPreview {
			t.Fatalf("claude_mcp lost copy = %+v source=%+v", view.ClaudeMCP, view.Source.ClaudeMCP)
		}
	}
}

func editClaudeJSONFile(t *testing.T, path string, mutate func(doc map[string]any)) {
	t.Helper()
	raw := readTestFile(t, path)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	mutate(doc)
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func claudeMCPServersFromDoc(t *testing.T, doc map[string]any) map[string]any {
	t.Helper()
	servers, ok := doc["mcpServers"].(map[string]any)
	if !ok {
		t.Fatalf("mcpServers is not an object: %#v", doc["mcpServers"])
	}
	return servers
}

func TestClaudeMCPLossDetectionMatrixAndRestore(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"claude"}, []string{"mcp"}, "", true, nil)
	srv, env := setup.srv, setup.env
	configPath := filepath.Join(env.cfg.Home, ".claude.json")
	original := readTestFile(t, configPath)
	restore := func() {
		if err := os.WriteFile(configPath, original, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	state := mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatalf("marker after claude MCP write = synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
	}
	rawState := readSyncStateRaw(t, env.cfg.StateFile)
	if strings.Contains(rawState, syncTestKey) || strings.Contains(rawState, "key_hash") || strings.Contains(rawState, "keyHash") {
		t.Fatal("state.json leaked key material or key hashes after Claude write")
	}
	view := fetchSyncPageView(t, srv, setup.session)
	assertClaudeMCPView(t, view, false)
	html := syncPageHTML(t, srv, setup.session, "/harness/sync")
	if strings.Contains(html, claudeMCPLostMessage) {
		t.Fatal("healthy Claude MCP config rendered loss warning")
	}

	// Changing only the credential value inside ~/.claude.json must never be
	// treated as loss and must never be persisted back into state.json.
	otherSyntheticKey := "sk-claude-mcp-test-key-only-change"
	editClaudeJSONFile(t, configPath, func(doc map[string]any) {
		servers := claudeMCPServersFromDoc(t, doc)
		entry, ok := servers["magpie-web-search"].(map[string]any)
		if !ok {
			t.Fatalf("magpie-web-search entry missing: %#v", servers["magpie-web-search"])
		}
		headers, ok := entry["headers"].(map[string]any)
		if !ok {
			t.Fatalf("headers missing: %#v", entry)
		}
		headers["Authorization"] = "Bearer " + otherSyntheticKey
	})
	view = fetchSyncPageView(t, srv, setup.session)
	assertClaudeMCPView(t, view, false)
	state = mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatal("key-only edit changed persisted marker")
	}
	if strings.Contains(readSyncStateRaw(t, env.cfg.StateFile), otherSyntheticKey) {
		t.Fatal("state.json persisted header credential from ~/.claude.json")
	}
	restore()

	// Removing any one of the four Magpie entries is detected as loss.
	for _, server := range claudeMCPServerNames() {
		editClaudeJSONFile(t, configPath, func(doc map[string]any) {
			delete(claudeMCPServersFromDoc(t, doc), server)
		})
		view = fetchSyncPageView(t, srv, setup.session)
		assertClaudeMCPView(t, view, true)
		restore()
	}

	// Wrong URL is detected; unreachable/other URL shape is not special-cased.
	editClaudeJSONFile(t, configPath, func(doc map[string]any) {
		servers := claudeMCPServersFromDoc(t, doc)
		entry := servers["magpie-hub"].(map[string]any)
		entry["url"] = "https://old.example/mcp/magpie/hub"
	})
	view = fetchSyncPageView(t, srv, setup.session)
	assertClaudeMCPView(t, view, true)
	html = syncPageHTML(t, srv, setup.session, "/harness/sync")
	for _, want := range []string{`data-claude-mcp-lost="true"`, claudeMCPLostMessage, claudeMCPLostNextStep, "去预览"} {
		if !strings.Contains(html, want) {
			t.Errorf("loss page missing %q", want)
		}
	}
	restore()

	// Missing, unparseable and mcpServers-less files all count as lost.
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	assertClaudeMCPView(t, fetchSyncPageView(t, srv, setup.session), true)
	if err := os.WriteFile(configPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertClaudeMCPView(t, fetchSyncPageView(t, srv, setup.session), true)
	if err := os.WriteFile(configPath, []byte("{\"mcpServers\":null}"), 0o600); err != nil {
		t.Fatal(err)
	}
	assertClaudeMCPView(t, fetchSyncPageView(t, srv, setup.session), true)

	// Restoring a correct ~/.claude.json externally clears the hint on the
	// next read without clearing or rewriting the persisted marker.
	restore()
	view = fetchSyncPageView(t, srv, setup.session)
	assertClaudeMCPView(t, view, false)
	state = mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatal("external restore cleared persisted marker")
	}

	// Deleting the file again and resyncing Claude's MCP restores it and
	// clears the hint, keeping the marker set.
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	assertClaudeMCPView(t, fetchSyncPageView(t, srv, setup.session), true)
	applySyncTestScope(t, srv, setup.session, setup.csrf, []string{"claude"}, []string{"mcp"}, "", true)
	if _, err := os.Stat(configPath); err != nil {
		t.Fatalf("resync did not restore .claude.json: %v", err)
	}
	view = fetchSyncPageView(t, srv, setup.session)
	assertClaudeMCPView(t, view, false)
	state = mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatal("resync marker changed unexpectedly")
	}
	if !strings.HasSuffix(string(readTestFile(t, configPath)), "\n") {
		t.Fatal("restored .claude.json is malformed")
	}
}

func claudeMCPServerNames() []string {
	return []string{"magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub"}
}

func TestClaudeMCPMarkerOnlySetOnRealMCPWriteAndNeverClearedByOtherWrites(t *testing.T) {
	t.Run("settings only never sets marker", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"claude"}, []string{"models"}, "", true, nil)
		state := mustSyncState(t, setup.srv)
		if state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != "" {
			t.Fatalf("settings-only marker = synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
		}
		if _, err := os.Stat(filepath.Join(setup.env.cfg.Home, ".claude", "settings.json")); err != nil {
			t.Fatalf("settings not written: %v", err)
		}
		if _, err := os.Stat(filepath.Join(setup.env.cfg.Home, ".claude.json")); !os.IsNotExist(err) {
			t.Fatalf("settings-only apply touched .claude.json: %v", err)
		}
		rawState := readSyncStateRaw(t, setup.env.cfg.StateFile)
		if strings.Contains(rawState, syncTestKey) {
			t.Fatal("state.json leaked key after Claude settings write")
		}

		// A later settings-only write leaves previous marker values unchanged.
		mutateSyncState(t, setup.srv, func(state *State) error {
			state.Sync.ClaudeMCPSynced = true
			state.Sync.ClaudeMCPBaseURL = "https://old.example"
			return nil
		})
		if err := os.Remove(filepath.Join(setup.env.cfg.Home, ".claude", "settings.json")); err != nil {
			t.Fatal(err)
		}
		applySyncTestScope(t, setup.srv, setup.session, setup.csrf, []string{"claude"}, []string{"models"}, "", true)
		state = mustSyncState(t, setup.srv)
		if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != "https://old.example" {
			t.Fatalf("settings-only write changed marker: synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
		}
	})

	t.Run("claude apply without separate consent writes config and updates marker", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"claude"}, []string{"mcp"}, "", true, nil)
		configPath := filepath.Join(setup.env.cfg.Home, ".claude.json")
		if err := os.Remove(configPath); err != nil {
			t.Fatal(err)
		}
		assertClaudeMCPView(t, fetchSyncPageView(t, setup.srv, setup.session), true)
		applySyncTestScope(t, setup.srv, setup.session, setup.csrf, []string{"claude"}, []string{"mcp"}, "", false)
		if _, err := os.Stat(configPath); err != nil {
			t.Fatalf("apply without separate consent did not write .claude.json: %v", err)
		}
		state := mustSyncState(t, setup.srv)
		if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
			t.Fatalf("claude apply marker: synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
		}
		assertClaudeMCPView(t, fetchSyncPageView(t, setup.srv, setup.session), false)
	})

	t.Run("unchanged claude MCP preview leaves marker unchanged", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"claude"}, []string{"mcp"}, "", true, nil)
		mutateSyncState(t, setup.srv, func(state *State) error {
			state.Sync.ClaudeMCPBaseURL = "https://old.example"
			return nil
		})
		configPath := filepath.Join(setup.env.cfg.Home, ".claude.json")
		beforeBytes, beforeTime := fileByteAndModTime(t, configPath)
		code, payload := syncPreviewCall(t, setup.srv, setup.session, setup.csrf, syncBody([]string{"claude"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		if response := decodeSyncPreview(t, payload); response.Preview == nil || response.Preview.HasChanges || response.Preview.Changes != 0 || response.ConfirmToken != "" {
			t.Fatalf("preview = %+v", response)
		}
		assertFileContentAndModTimeUnchanged(t, configPath, beforeBytes, beforeTime)
		state := mustSyncState(t, setup.srv)
		if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != "https://old.example" {
			t.Fatalf("unchanged preview changed marker: synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
		}
		// The stale base URL no longer matches the intact file, so the loss
		// hint remains visible until an actual Claude MCP write/change updates it.
		assertClaudeMCPView(t, fetchSyncPageView(t, setup.srv, setup.session), true)
	})

	t.Run("blocked claude MCP preview never sets marker", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh"}, []string{"mcp"}, "", false, nil)
		configPath := filepath.Join(setup.env.cfg.Home, ".claude.json")
		if err := os.WriteFile(configPath, []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		code, payload := syncPreviewCall(t, setup.srv, setup.session, setup.csrf, syncBody([]string{"claude"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		response := decodeSyncPreview(t, payload)
		if response.ConfirmToken != "" || response.Preview == nil || !response.Preview.Blocked {
			t.Fatalf("blocked preview = %+v", response)
		}
		state := mustSyncState(t, setup.srv)
		if state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != "" {
			t.Fatalf("blocked plan changed marker: synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
		}
		if string(readTestFile(t, configPath)) != "{not-json" {
			t.Fatal("blocked plan rewrote corrupt .claude.json")
		}
	})
}

func TestSyncRuntimeHomeResolution(t *testing.T) {
	if got := syncRuntimeHome(Config{Home: "/fallback/home", Env: func(string) string { return "  " }}); got != "/fallback/home" {
		t.Fatalf("empty env HOME resolved to %q", got)
	}
	if got := syncRuntimeHome(Config{Home: "/fallback/home", Env: func(name string) string {
		if name == "HOME" {
			return "  /env/home  "
		}
		return ""
	}}); got != "/env/home" {
		t.Fatalf("env HOME resolved to %q", got)
	}
}

func TestSyncStateValidationClaudeMCPMarkers(t *testing.T) {
	if err := validateSyncState(SyncState{ClaudeMCPSynced: true}); err == nil {
		t.Fatal("synced marker without base URL unexpectedly validated")
	}
	for _, bad := range []string{" https://magpie.example", "https://magpie.example/", "magpie.example", "ftp://magpie.example", "https://magpie.example/?x=1", "https://magpie.example/#frag"} {
		if err := validateSyncState(SyncState{ClaudeMCPSynced: true, ClaudeMCPBaseURL: bad}); err == nil {
			t.Fatalf("invalid base URL %q unexpectedly validated", bad)
		}
	}
	if err := validateSyncState(SyncState{ClaudeMCPSynced: true, ClaudeMCPBaseURL: "https://magpie.example"}); err != nil {
		t.Fatalf("valid marker rejected: %v", err)
	}
	if err := validateSyncState(SyncState{LastReconcile: &SyncReconcileRecord{Trigger: "bogus", Status: "ok"}}); err == nil {
		t.Fatal("invalid reconcile trigger unexpectedly validated")
	}
}
