package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

type reconcileTestSetup struct {
	srv     *Server
	env     *testEnv
	session *http.Cookie
	csrf    string
}

func applySyncTestScope(t *testing.T, srv *Server, session *http.Cookie, csrf string, targets, contents []string, defaultModel string, consent bool) map[string]any {
	t.Helper()
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody(targets, contents, defaultModel, ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	response := decodeSyncPreview(t, payload)
	if response.ConfirmToken == "" {
		t.Fatalf("preview returned no token: %+v", payload)
	}
	body := map[string]any{"confirm_token": response.ConfirmToken}
	if consent {
		body["claude_consent"] = true
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", body)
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

func setupTakeoverConfirmedSync(t *testing.T, g *magpieTestGateway, targets, contents []string, defaultModel string, consent bool, mutate func(*testEnv)) reconcileTestSetup {
	t.Helper()
	srv, env := startSyncTestEnv(t, g, mutate)
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": syncTestKey,
	})
	if code != http.StatusOK {
		t.Fatalf("save takeover code=%d payload=%v", code, payload)
	}
	syncQueryAndRefresh(t, srv, session, csrf)
	applySyncTestScope(t, srv, session, csrf, targets, contents, defaultModel, consent)
	return reconcileTestSetup{srv: srv, env: env, session: session, csrf: csrf}
}

func waitSyncReconcileTerminal(t *testing.T, srv *Server, session *http.Cookie) SyncPageView {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.Reconcile != nil && view.Reconcile.Status != SyncReconcileStatusRunning && !view.Reconcile.Running {
			return view
		}
		if time.Now().After(deadline) {
			t.Fatalf("reconcile did not finish: %+v", view.Reconcile)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func mutateSyncState(t *testing.T, srv *Server, mutate func(*State) error) {
	t.Helper()
	if err := srv.runtime.store.Update(func(state *State) error {
		return mutate(state)
	}); err != nil {
		t.Fatalf("update sync state: %v", err)
	}
}

func setTakeoverStateTarget(t *testing.T, srv *Server, raw string) {
	t.Helper()
	target, err := ParseCredentialTarget(raw)
	if err != nil {
		t.Fatalf("ParseCredentialTarget(%q): %v", raw, err)
	}
	state := mustSyncState(t, srv)
	version := state.CredentialVersionCounter + 1
	if err := srv.runtime.store.PutCredential(ServiceMagpie, magpieKeyField, target, version, []byte(syncTestKey)); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	mutateSyncState(t, srv, func(state *State) error {
		if state.Connections.Magpie.Saved == nil || state.Connections.Magpie.Effective == nil {
			return errors.New("takeover connection records missing")
		}
		saved := copyConnectionRecord(state.Connections.Magpie.Saved)
		saved.Target = target
		saved.CredentialVersion = version
		effective := copyConnectionRecord(saved)
		state.Connections.Magpie.Saved = saved
		state.Connections.Magpie.Effective = effective
		connection := SyncConnectionBinding{
			Mode:              ConnectionModeTakeover,
			Target:            target,
			CredentialVersion: version,
		}
		state.Sync.Connection = &connection
		return nil
	})
	srv.runtime.magpieClearResults()
}

func readTestFile(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return raw
}

func fileByteAndModTime(t *testing.T, path string) ([]byte, time.Time) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	return readTestFile(t, path), info.ModTime()
}

func assertFileContentAndModTimeUnchanged(t *testing.T, path string, raw []byte, modTime time.Time) {
	t.Helper()
	afterRaw, afterTime := fileByteAndModTime(t, path)
	if !bytes.Equal(raw, afterRaw) || !modTime.Equal(afterTime) {
		t.Fatalf("%s changed: content equal=%v modtime before=%v after=%v", path, bytes.Equal(raw, afterRaw), modTime, afterTime)
	}
}

func claudeMCPTestPaths() []string {
	names := make([]string, 0, len(render.MCPServers))
	for _, server := range render.MCPServers {
		names = append(names, server.Name)
	}
	return names
}

func TestSyncReconcileStartupRepairsOfflineAndIsIdempotent(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	var blockNetwork atomic.Bool
	var outboundDials atomic.Int64
	var resolveCalls atomic.Int64
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, func(env *testEnv) {
		prevDial := env.cfg.DialProxy
		env.cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if blockNetwork.Load() {
				outboundDials.Add(1)
				return nil, errors.New("synthetic outbound dial blocked")
			}
			return prevDial(ctx, network, addr)
		}
		prevResolve := env.cfg.ResolveHostIP
		env.cfg.ResolveHostIP = func(host string) ([]string, error) {
			if blockNetwork.Load() {
				resolveCalls.Add(1)
				return nil, errors.New("synthetic DNS lookup blocked")
			}
			return prevResolve(host)
		}
	})
	srv, env := setup.srv, setup.env

	state := mustSyncState(t, srv)
	if state.Sync.ModelsSnapshot == nil || len(state.Sync.ModelsSnapshot) != 1 || state.Sync.ModelsSnapshot[0].ID != "demo/base" {
		t.Fatalf("models snapshot = %+v", state.Sync.ModelsSnapshot)
	}
	rawState := readSyncStateRaw(t, env.cfg.StateFile)
	if strings.Contains(rawState, syncTestKey) || strings.Contains(rawState, "key_hash") || strings.Contains(rawState, "keyHash") {
		t.Fatal("state.json leaked key material or key hashes")
	}

	// Non-Claude sentinel files must stay untouched by startup reconcile.
	claudeSettingsPath := filepath.Join(env.cfg.Home, ".claude", "settings.json")
	claudeConfigPath := filepath.Join(env.cfg.Home, ".claude.json")
	if err := os.WriteFile(claudeSettingsPath, []byte("{\"env\":{\"KEEP\":\"sentinel\"}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeConfigPath, []byte("{\"mcpServers\":{\"user\":{\"type\":\"stdio\",\"command\":\"user\"}}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	claudeSettings, claudeSettingsTime := fileByteAndModTime(t, claudeSettingsPath)
	claudeConfig, claudeConfigTime := fileByteAndModTime(t, claudeConfigPath)

	// First reconcile with everything already in sync must not rewrite files.
	beforeIdle := snapshotSyncHome(t, env.cfg.Home)
	gatewayBefore := len(g.requestSnapshot())
	srv.runtime.startupSyncReconcile()
	assertSyncHomeUnchanged(t, beforeIdle, snapshotSyncHome(t, env.cfg.Home))
	if len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("idle startup reconcile contacted the gateway")
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusUnchanged || view.Reconcile.Summary != "已完成，无需变更" ||
		view.Reconcile.Trigger != SyncReconcileTriggerStartup || len(view.Reconcile.Items) != 2 ||
		view.Reconcile.AtText == "" || view.Reconcile.AtTitle == "" || view.Reconcile.AtDatetime == "" {
		t.Fatalf("idle reconcile view = %+v", view.Reconcile)
	}
	if view.Reconcile.Items[0].Tool != "dsh" || view.Reconcile.Items[1].Tool != "codex" {
		t.Fatalf("reconcile item order = %+v", view.Reconcile.Items)
	}

	// Corrupt DSH and remove Codex managed files, then prove startup reconcile
	// repairs them without any outbound gateway/DNS traffic.
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	codexConfigPath := filepath.Join(env.cfg.Home, ".codex", "config.toml")
	codexModelsPath := filepath.Join(env.cfg.Home, ".codex", "models.json")
	wantDSH := readTestFile(t, dshPath)
	wantCodexConfig := readTestFile(t, codexConfigPath)
	wantCodexModels := readTestFile(t, codexModelsPath)
	if err := os.Remove(dshPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(codexConfigPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(codexModelsPath); err != nil {
		t.Fatal(err)
	}

	blockNetwork.Store(true)
	dialBefore := outboundDials.Load()
	resolveBefore := resolveCalls.Load()
	gatewayBefore = len(g.requestSnapshot())

	srv.runtime.startupSyncReconcile()

	if outboundDials.Load() != dialBefore || resolveCalls.Load() != resolveBefore {
		t.Fatalf("startup reconcile attempted outbound network: dials=%d resolves=%d", outboundDials.Load()-dialBefore, resolveCalls.Load()-resolveBefore)
	}
	if len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("startup reconcile made a gateway request")
	}
	if !bytes.Equal(readTestFile(t, dshPath), wantDSH) || !bytes.Equal(readTestFile(t, codexConfigPath), wantCodexConfig) || !bytes.Equal(readTestFile(t, codexModelsPath), wantCodexModels) {
		t.Fatal("startup reconcile did not repair DSH/Codex managed files")
	}
	assertFileContentAndModTimeUnchanged(t, claudeSettingsPath, claudeSettings, claudeSettingsTime)
	assertFileContentAndModTimeUnchanged(t, claudeConfigPath, claudeConfig, claudeConfigTime)

	state = mustSyncState(t, srv)
	record := state.Sync.LastReconcile
	if record == nil || record.Status != SyncReconcileStatusOK || record.Trigger != SyncReconcileTriggerStartup ||
		len(record.Items) != 2 || record.Items[0].Tool != "dsh" || record.Items[0].Result != SyncResultWritten ||
		record.Items[1].Tool != "codex" || record.Items[1].Result != SyncResultWritten {
		t.Fatalf("repair record = %+v", record)
	}
	if state.LastSync == nil || state.LastSync.Status != SyncStatusWritten {
		t.Fatalf("manual LastSync overwritten: %+v", state.LastSync)
	}
	view = decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.Reconcile == nil || view.Reconcile.Summary != "DSH 已补齐变更，Codex 已补齐变更" || view.Reconcile.Status != SyncReconcileStatusOK {
		t.Fatalf("repair view = %+v", view.Reconcile)
	}
	html := syncPageHTML(t, srv, setup.session, "/harness/sync")
	for _, want := range []string{`data-reconcile-status="ok"`, "重启自动核对", "DSH 已补齐变更，Codex 已补齐变更", `<time title=`, `datetime="`} {
		if !strings.Contains(html, want) {
			t.Errorf("sync page missing %q", want)
		}
	}

	// A second pass after repair is idempotent and rewrites nothing.
	beforeSecond := snapshotSyncHome(t, env.cfg.Home)
	srv.runtime.startupSyncReconcile()
	assertSyncHomeUnchanged(t, beforeSecond, snapshotSyncHome(t, env.cfg.Home))
	view = decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusUnchanged || view.Reconcile.Summary != "已完成，无需变更" {
		t.Fatalf("second reconcile view = %+v", view.Reconcile)
	}
	if outboundDials.Load() != dialBefore || resolveCalls.Load() != resolveBefore || len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("idempotent startup reconcile performed network access")
	}
}

func TestStartRuntimeStartupWaitsForStartupRenderBeforeReconcile(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	wantDSH := readTestFile(t, dshPath)
	if err := os.Remove(dshPath); err != nil {
		t.Fatal(err)
	}
	if !srv.runtime.magpieRenderMu.TryLock() {
		t.Fatal("render lock unexpectedly busy")
	}
	unlocked := false
	defer func() {
		if !unlocked {
			srv.runtime.magpieRenderMu.Unlock()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startRuntimeStartup(srv.runtime, ctx)

	// startupAuto returns immediately in this fixture; reconcile must still
	// wait for the startup render goroutine instead of recording a lock skip.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		if record := srv.runtime.currentReconcileRecord(mustSyncState(t, srv)); record != nil {
			t.Fatalf("reconcile ran while startup render held the lock: %+v", record)
		}
		time.Sleep(10 * time.Millisecond)
	}
	srv.runtime.magpieRenderMu.Unlock()
	unlocked = true

	view := waitSyncReconcileTerminal(t, srv, setup.session)
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusOK || view.Reconcile.Trigger != SyncReconcileTriggerStartup {
		t.Fatalf("reconcile after startup render = %+v", view.Reconcile)
	}
	if !bytes.Equal(readTestFile(t, dshPath), wantDSH) {
		t.Fatal("startup reconcile did not repair DSH after startup render completed")
	}
}

func TestSyncReconcileDefaultModelMissingFromSnapshotWarnsAndContinues(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "", false, nil)
	srv, env := setup.srv, setup.env
	mutateSyncState(t, srv, func(state *State) error {
		if len(state.Sync.ModelsSnapshot) != 1 {
			return errors.New("expected one snapshot model")
		}
		model := state.Sync.ModelsSnapshot[0]
		model.ID = "other/model"
		state.Sync.ModelsSnapshot = []render.Model{model}
		state.Sync.ChangeDefault = true
		state.Sync.DefaultModel = "demo/base"
		return nil
	})
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	if err := os.Remove(dshPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(env.cfg.Home, ".codex", "models.json")); err != nil {
		t.Fatal(err)
	}
	gatewayBefore := len(g.requestSnapshot())
	srv.runtime.startupSyncReconcile()
	if len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("startup reconcile contacted the gateway")
	}
	wantWarning := "默认模型 demo/base 不在已保存模型快照中，本次未切换默认模型。"
	state := mustSyncState(t, srv)
	record := state.Sync.LastReconcile
	if record == nil || record.Status != SyncReconcileStatusOK {
		t.Fatalf("record = %+v", record)
	}
	foundWarning := false
	for _, warning := range record.Warnings {
		if warning == wantWarning {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("warnings = %+v, want %q", record.Warnings, wantWarning)
	}
	if strings.Contains(string(readTestFile(t, dshPath)), "demo/base") {
		t.Fatal("reconcile switched DSH default model despite missing snapshot model")
	}
	codexModels := string(readTestFile(t, filepath.Join(env.cfg.Home, ".codex", "models.json")))
	if !strings.Contains(codexModels, "other/model") || strings.Contains(codexModels, "demo/base") {
		t.Fatalf("codex models = %s", codexModels)
	}
	codexConfig := string(readTestFile(t, filepath.Join(env.cfg.Home, ".codex", "config.toml")))
	if strings.Contains(codexConfig, `"demo/base"`) || strings.Contains(codexConfig, `model = "demo/base"`) {
		t.Fatalf("reconcile switched Codex default model: %s", codexConfig)
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.Reconcile == nil || len(view.Reconcile.Warnings) != 1 || view.Reconcile.Warnings[0] != wantWarning {
		t.Fatalf("view warnings = %+v", view.Reconcile)
	}
	html := syncPageHTML(t, srv, setup.session, "/harness/sync")
	if !strings.Contains(html, wantWarning) {
		t.Fatal("sync page missing default model warning")
	}
}

func TestSyncReconcileSkipsInheritedAndDisabled(t *testing.T) {
	t.Run("inherited", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		before := snapshotSyncHome(t, env.cfg.Home)
		gatewayBefore := len(g.requestSnapshot())
		srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
		if len(g.requestSnapshot()) != gatewayBefore {
			t.Fatal("inherited reconcile contacted gateway")
		}
		state := mustSyncState(t, srv)
		if state.Sync.LastReconcile != nil {
			t.Fatalf("inherited reconcile recorded %+v", state.Sync.LastReconcile)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || view.Reconcile.Reason != syncReconcileNonTakeoverText || view.Reconcile.Summary != syncReconcileNonTakeoverText {
			t.Fatalf("inherited reconcile view = %+v", view.Reconcile)
		}
		html := syncPageHTML(t, srv, session, "/harness/sync")
		if !strings.Contains(html, "重启自动核对") || !strings.Contains(html, syncReconcileNonTakeoverText) {
			t.Fatal("inherited sync page missing non-takeover reconcile note")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		mutateSyncState(t, setup.srv, func(state *State) error {
			state.Connections.Magpie.Mode = ConnectionModeDisabled
			return nil
		})
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		gatewayBefore := len(g.requestSnapshot())
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		if len(g.requestSnapshot()) != gatewayBefore {
			t.Fatal("disabled reconcile contacted gateway")
		}
		state := mustSyncState(t, setup.srv)
		if state.Sync.LastReconcile != nil {
			t.Fatalf("disabled reconcile recorded %+v", state.Sync.LastReconcile)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || view.Reconcile.Reason != syncReconcileNonTakeoverText {
			t.Fatalf("disabled reconcile view = %+v", view.Reconcile)
		}
	})
}

func TestSyncReconcileSkipMatrix(t *testing.T) {
	t.Run("unconfirmed scope", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": syncTestKey,
		})
		if code != http.StatusOK {
			t.Fatalf("save code=%d payload=%v", code, payload)
		}
		before := snapshotSyncHome(t, env.cfg.Home)
		srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
		state := mustSyncState(t, srv)
		record := state.Sync.LastReconcile
		if record == nil || record.Status != SyncReconcileStatusSkipped || record.Action != SyncReconcileActionPreview || !strings.Contains(record.Reason, "尚未确认配置同步范围") {
			t.Fatalf("unconfirmed record = %+v", record)
		}
	})

	t.Run("binding changed", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		mutateSyncState(t, setup.srv, func(state *State) error {
			if state.Sync.Connection == nil {
				return errors.New("missing connection")
			}
			state.Sync.Connection.CredentialVersion = 999
			return nil
		})
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		gatewayBefore := len(g.requestSnapshot())
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		if len(g.requestSnapshot()) != gatewayBefore {
			t.Fatal("binding mismatch reconcile contacted gateway")
		}
		state := mustSyncState(t, setup.srv)
		record := state.Sync.LastReconcile
		if record == nil || record.Status != SyncReconcileStatusSkipped || record.Action != SyncReconcileActionPreview || record.Reason != syncReconcileBindingChanged {
			t.Fatalf("binding mismatch record = %+v", record)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Action != SyncReconcileActionPreview || view.Reconcile.Summary != "已跳过："+syncReconcileBindingChanged || view.Reconcile.NextStep == "" {
			t.Fatalf("binding mismatch view = %+v", view.Reconcile)
		}
		html := syncPageHTML(t, setup.srv, setup.session, "/harness/sync")
		if !strings.Contains(html, "已跳过："+syncReconcileBindingChanged) || !strings.Contains(html, "去预览") {
			t.Fatal("binding mismatch HTML missing preview guidance")
		}
		if tag := tagFor(t, html, "sync-reconcile-preview"); strings.Contains(tag, " hidden") {
			t.Fatalf("preview button should be visible: %s", tag)
		}
		if tag := tagFor(t, html, "sync-reconcile-retry"); !strings.Contains(tag, " hidden") {
			t.Fatalf("retry button should be hidden: %s", tag)
		}
	})

	t.Run("claude only has no auto tool", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"claude"}, []string{"models", "mcp"}, "demo/base", true, nil)
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		gatewayBefore := len(g.requestSnapshot())
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		if len(g.requestSnapshot()) != gatewayBefore {
			t.Fatal("claude-only reconcile contacted gateway")
		}
		state := mustSyncState(t, setup.srv)
		record := state.Sync.LastReconcile
		if record == nil || record.Status != SyncReconcileStatusSkipped || record.Action != SyncReconcileActionPreview || !strings.Contains(record.Reason, "没有可自动核对的工具") {
			t.Fatalf("claude-only record = %+v", record)
		}
		if len(record.Items) != 0 {
			t.Fatalf("claude-only reconcile wrote items: %+v", record.Items)
		}
	})

	t.Run("missing models snapshot", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		mutateSyncState(t, setup.srv, func(state *State) error {
			state.Sync.ModelsSnapshot = nil
			return nil
		})
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		state := mustSyncState(t, setup.srv)
		record := state.Sync.LastReconcile
		if record == nil || record.Status != SyncReconcileStatusSkipped || record.Action != SyncReconcileActionPreview || record.Reason != syncReconcileMissingSnapshot {
			t.Fatalf("missing snapshot record = %+v", record)
		}
		html := syncPageHTML(t, setup.srv, setup.session, "/harness/sync")
		if !strings.Contains(html, syncReconcileMissingSnapshot) || !strings.Contains(html, "去预览") {
			t.Fatal("missing snapshot HTML missing preview guidance")
		}
	})

	t.Run("mcp only without snapshot reconciles", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh"}, []string{"mcp"}, "", false, nil)
		state := mustSyncState(t, setup.srv)
		if len(state.Sync.ModelsSnapshot) != 0 {
			t.Fatalf("mcp-only snapshot = %+v", state.Sync.ModelsSnapshot)
		}
		dshPath := filepath.Join(setup.env.cfg.Home, ".dsh", "cordis.patch.yml")
		if err := os.Remove(dshPath); err != nil {
			t.Fatal(err)
		}
		gatewayBefore := len(g.requestSnapshot())
		setup.srv.runtime.startupSyncReconcile()
		if len(g.requestSnapshot()) != gatewayBefore {
			t.Fatal("mcp-only reconcile contacted gateway")
		}
		state = mustSyncState(t, setup.srv)
		record := state.Sync.LastReconcile
		if record == nil || record.Status != SyncReconcileStatusOK || len(record.Items) != 1 || record.Items[0].Tool != "dsh" || record.Items[0].Result != SyncResultWritten {
			t.Fatalf("mcp-only record = %+v", record)
		}
	})
}

func TestSyncReconcileSkipsOnLockRecoveryPendingAndReadOnly(t *testing.T) {
	t.Run("lock busy", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		setup.srv.runtime.lockErr = ErrRuntimeLockBusy
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		state := mustSyncState(t, setup.srv)
		if state.Sync.LastReconcile != nil {
			t.Fatalf("lock busy skip should stay memory-only, got %+v", state.Sync.LastReconcile)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || view.Reconcile.Action != SyncReconcileActionRetry ||
			!strings.Contains(view.Reconcile.Reason, "运行锁") || !strings.Contains(view.Reconcile.NextStep, "等待另一个入口") {
			t.Fatalf("lock busy view = %+v", view.Reconcile)
		}
		html := syncPageHTML(t, setup.srv, setup.session, "/harness/sync")
		if !strings.Contains(html, "重启自动核对") || !strings.Contains(html, view.Reconcile.Reason) || !strings.Contains(html, view.Reconcile.NextStep) {
			t.Fatal("lock busy sync page missing round reconcile reason/next step")
		}
		if tag := tagFor(t, html, "sync-reconcile-retry"); !strings.Contains(tag, " disabled") {
			t.Fatalf("lock busy retry button should be disabled: %s", tag)
		}
	})

	t.Run("state read-only via corrupt state file", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		if err := os.WriteFile(setup.env.cfg.StateFile, []byte("{not-json"), 0o600); err != nil {
			t.Fatal(err)
		}
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || !strings.Contains(view.Reconcile.Reason, "状态存储只读") || view.Reconcile.NextStep == "" {
			t.Fatalf("read-only view = %+v", view.Reconcile)
		}
	})

	t.Run("state error field", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		setup.srv.runtime.stateErr = ErrStateUnavailable
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || !strings.Contains(view.Reconcile.Reason, "状态存储只读") {
			t.Fatalf("stateErr view = %+v", view.Reconcile)
		}
	})

	t.Run("manual recovery", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		setup.srv.runtime.setRecovery(errors.New("synthetic manual recovery"))
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		state := mustSyncState(t, setup.srv)
		if state.Sync.LastReconcile != nil {
			t.Fatalf("recovery skip should stay memory-only, got %+v", state.Sync.LastReconcile)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || !strings.Contains(view.Reconcile.Reason, "人工恢复") || view.Reconcile.Action != "" {
			t.Fatalf("recovery view = %+v", view.Reconcile)
		}
	})

	t.Run("pending mode switch", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		state := mustSyncState(t, setup.srv)
		pending := RuntimeModePending{
			Version:          RuntimeModePendingVersion,
			Service:          ServiceMagpie,
			BaselineRevision: state.Revision,
			TargetRevision:   state.Revision + 1,
			Mode:             ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode:      ConnectionModeTakeover,
				Saved:     copyConnectionRecord(state.Connections.Magpie.Saved),
				Effective: copyConnectionRecord(state.Connections.Magpie.Effective),
			},
		}
		paths := RuntimeContractForHome(setup.env.cfg.Home)
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatalf("write pending: %v", err)
		}
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		state = mustSyncState(t, setup.srv)
		if state.Sync.LastReconcile != nil {
			t.Fatalf("pending skip should stay memory-only, got %+v", state.Sync.LastReconcile)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusSkipped || !strings.Contains(view.Reconcile.Reason, "模式切换尚未完成") {
			t.Fatalf("pending view = %+v", view.Reconcile)
		}
	})

	t.Run("loopback address", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		setTakeoverStateTarget(t, setup.srv, "https://127.0.0.1:9443")
		before := snapshotSyncHome(t, setup.env.cfg.Home)
		gatewayBefore := len(g.requestSnapshot())
		setup.srv.runtime.startupSyncReconcile()
		assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, setup.env.cfg.Home))
		if len(g.requestSnapshot()) != gatewayBefore {
			t.Fatal("loopback reconcile contacted gateway")
		}
		state := mustSyncState(t, setup.srv)
		record := state.Sync.LastReconcile
		if record == nil || record.Status != SyncReconcileStatusSkipped || record.Action != SyncReconcileActionPreview ||
			!strings.Contains(record.Reason, "回环或未指定地址") || !strings.Contains(record.NextStep, "改用可经代理访问的地址") {
			t.Fatalf("loopback record = %+v", record)
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, setup.srv, setup.session, "/api/sync"))
		if view.Reconcile == nil || view.Reconcile.Action != SyncReconcileActionPreview || !strings.Contains(view.Reconcile.Reason, "改用可经代理访问的地址") {
			t.Fatalf("loopback view = %+v", view.Reconcile)
		}
	})
}

func TestSyncReconcileAddressPredicateShared(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startSyncTestEnv(t, g, nil)
	cfg := srv.runtime.cfg.withDefaults()
	validTarget, err := ParseCredentialTarget("https://magpie.example")
	if err != nil {
		t.Fatal(err)
	}
	loopTarget, err := ParseCredentialTarget("https://127.0.0.1:9443")
	if err != nil {
		t.Fatal(err)
	}
	unspecifiedTarget, err := ParseCredentialTarget("https://0.0.0.0")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateCredentialTargetLocally(cfg, ConnectionModeTakeover, validTarget); err != nil {
		t.Fatalf("valid target rejected: %v", err)
	}
	for name, target := range map[string]CredentialTarget{"loopback": loopTarget, "unspecified": unspecifiedTarget, "empty": {}} {
		if err := validateCredentialTargetLocally(cfg, ConnectionModeTakeover, target); err == nil {
			t.Fatalf("%s target unexpectedly accepted", name)
		}
	}
	state := State{
		Connections: ConnectionsState{Magpie: ServiceConnectionState{
			Mode:  ConnectionModeTakeover,
			Saved: &ConnectionRecord{Target: validTarget, CredentialField: magpieKeyField, CredentialVersion: 1},
		}},
	}
	if !srv.runtime.magpieGoSyncAddressValid(state, ConnectionModeTakeover) {
		t.Fatal("shared predicate rejected valid takeover target")
	}
	for name, target := range map[string]CredentialTarget{"loopback": loopTarget, "unspecified": unspecifiedTarget} {
		state.Connections.Magpie.Saved.Target = target
		if srv.runtime.magpieGoSyncAddressValid(state, ConnectionModeTakeover) {
			t.Fatalf("shared predicate accepted %s target", name)
		}
	}
	state.Connections.Magpie.Saved.Target = CredentialTarget{}
	if srv.runtime.magpieGoSyncAddressValid(state, ConnectionModeTakeover) {
		t.Fatal("shared predicate accepted empty target")
	}
}

func TestSyncReconcileClaudeNeverWritesAndOfflineProof(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", true, nil)
	srv, env := setup.srv, setup.env
	state := mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatalf("claude marker = synced:%v base:%q", state.Sync.ClaudeMCPSynced, state.Sync.ClaudeMCPBaseURL)
	}
	claudeConfigPath := filepath.Join(env.cfg.Home, ".claude.json")
	claudeSettingsPath := filepath.Join(env.cfg.Home, ".claude", "settings.json")
	// Corrupt Claude's MCP entries (simulating a recreated container) while
	// leaving settings intact. Startup and retry must not write either file.
	raw := readTestFile(t, claudeConfigPath)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	servers, _ := doc["mcpServers"].(map[string]any)
	delete(servers, "magpie-hub")
	corruptRaw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeConfigPath, append(corruptRaw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	configBefore, configTime := fileByteAndModTime(t, claudeConfigPath)
	settingsBefore, settingsTime := fileByteAndModTime(t, claudeSettingsPath)

	gatewayBefore := len(g.requestSnapshot())
	srv.runtime.startupSyncReconcile()
	assertFileContentAndModTimeUnchanged(t, claudeConfigPath, configBefore, configTime)
	assertFileContentAndModTimeUnchanged(t, claudeSettingsPath, settingsBefore, settingsTime)
	if len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("startup reconcile contacted gateway")
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusUnchanged {
		t.Fatalf("startup reconcile = %+v", view.Reconcile)
	}
	if view.ClaudeMCP == nil || !view.ClaudeMCP.Lost || view.ClaudeMCP.Message != claudeMCPLostMessage || view.ClaudeMCP.NextStep != claudeMCPLostNextStep || view.ClaudeMCP.Action != SyncReconcileActionPreview {
		t.Fatalf("claude mcp view = %+v", view.ClaudeMCP)
	}
	state = mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatal("loss detection cleared persisted claude marker")
	}

	// Manual retry uses the same offline reconcile; Claude is still filtered.
	code, payload := apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	if code != http.StatusOK || payload["status"] != SyncReconcileStatusRunning {
		t.Fatalf("retry code=%d payload=%v", code, payload)
	}
	view = waitSyncReconcileTerminal(t, srv, setup.session)
	if view.Reconcile == nil || view.Reconcile.Trigger != SyncReconcileTriggerManualRetry || view.Reconcile.Status != SyncReconcileStatusUnchanged {
		t.Fatalf("retry reconcile view = %+v", view.Reconcile)
	}
	for _, item := range view.Reconcile.Items {
		if item.Tool == "claude" {
			t.Fatalf("reconcile retry recorded Claude item: %+v", item)
		}
	}
	assertFileContentAndModTimeUnchanged(t, claudeConfigPath, configBefore, configTime)
	assertFileContentAndModTimeUnchanged(t, claudeSettingsPath, settingsBefore, settingsTime)
	if len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("reconcile retry contacted gateway")
	}
	state = mustSyncState(t, srv)
	if !state.Sync.ClaudeMCPSynced || state.Sync.ClaudeMCPBaseURL != g.target {
		t.Fatal("retry cleared persisted claude marker")
	}
}

func TestSyncReconcileRetryAuthConflictAndNormalRun(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env

	// Unauthenticated requests are rejected before any work.
	code, _ := apiJSONCall(t, srv, nil, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("unauth retry code=%d, want 401", code)
	}
	// Missing CSRF token is rejected.
	code, _ = apiJSONCall(t, srv, setup.session, "", http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	if code != http.StatusForbidden {
		t.Fatalf("missing CSRF retry code=%d, want 403", code)
	}
	// Cross-origin requests are rejected by the strict origin middleware.
	rawReq := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:18443/api/sync/reconcile-retry", strings.NewReader("{}"))
	rawReq.Header.Set("Content-Type", "application/json")
	rawReq.Header.Set("Origin", "https://evil.example")
	rawReq.Header.Set("X-CSRF-Token", setup.csrf)
	rawReq.AddCookie(setup.session)
	rawRec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rawRec, rawReq)
	if rawRec.Code != http.StatusForbidden {
		t.Fatalf("bad origin retry code=%d body=%s, want 403", rawRec.Code, rawRec.Body.String())
	}

	// Holding opMu models a concurrent write/HTTP operation.
	srv.runtime.opMu <- struct{}{}
	code, payload := apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	<-srv.runtime.opMu
	if code != http.StatusConflict || payload["code"] != "operation_conflict" || payload["error"] != syncReconcileConflictMessage {
		t.Fatalf("conflict retry code=%d payload=%v", code, payload)
	}

	// Corrupt DSH so the accepted retry actually repairs it.
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	wantDSH := readTestFile(t, dshPath)
	if err := os.Remove(dshPath); err != nil {
		t.Fatal(err)
	}
	lastSyncBefore := mustSyncState(t, srv).LastSync
	gatewayBefore := len(g.requestSnapshot())
	code, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	if code != http.StatusOK || payload["status"] != SyncReconcileStatusRunning {
		t.Fatalf("retry code=%d payload=%v", code, payload)
	}
	view := waitSyncReconcileTerminal(t, srv, setup.session)
	if view.Reconcile == nil || view.Reconcile.Trigger != SyncReconcileTriggerManualRetry || view.Reconcile.Status != SyncReconcileStatusOK ||
		len(view.Reconcile.Items) != 2 || view.Reconcile.Items[0].Tool != "dsh" || view.Reconcile.Items[0].Result != SyncResultWritten ||
		view.Reconcile.Items[1].Tool != "codex" || view.Reconcile.Items[1].Result != SyncResultUnchanged {
		t.Fatalf("retry view = %+v", view.Reconcile)
	}
	if !bytes.Equal(readTestFile(t, dshPath), wantDSH) {
		t.Fatal("retry did not repair DSH config")
	}
	if len(g.requestSnapshot()) != gatewayBefore {
		t.Fatal("retry contacted gateway")
	}
	state := mustSyncState(t, srv)
	if state.Sync.LastReconcile == nil || state.Sync.LastReconcile.Trigger != SyncReconcileTriggerManualRetry {
		t.Fatalf("persisted reconcile = %+v", state.Sync.LastReconcile)
	}
	if state.LastSync == nil || lastSyncBefore == nil || state.LastSync.At != lastSyncBefore.At || state.LastSync.Status != lastSyncBefore.Status {
		t.Fatalf("reconcile overwrote LastSync: before=%+v after=%+v", lastSyncBefore, state.LastSync)
	}
}

func TestSyncReconcileRetryRunningStateAndConcurrencyConflict(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	if err := os.Remove(dshPath); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var blockOnce sync.Once
	srv.runtime.syncFileRename = func(oldPath, newPath string) error {
		blockOnce.Do(func() {
			close(entered)
			<-release
		})
		return os.Rename(oldPath, newPath)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()

	code, payload := apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	if code != http.StatusOK || payload["status"] != SyncReconcileStatusRunning {
		t.Fatalf("retry code=%d payload=%v", code, payload)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("retry never reached apply")
	}
	// While the retry holds the write lock and render mutex, the state shows
	// running and a second retry receives operation_conflict.
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusRunning || !view.Reconcile.Running || view.Reconcile.Trigger != SyncReconcileTriggerManualRetry {
		t.Fatalf("running view = %+v", view.Reconcile)
	}
	state := mustSyncState(t, srv)
	if state.Sync.LastReconcile == nil || state.Sync.LastReconcile.Status != SyncReconcileStatusRunning || state.Sync.LastReconcile.Trigger != SyncReconcileTriggerManualRetry {
		t.Fatalf("running persisted record = %+v", state.Sync.LastReconcile)
	}
	code, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	if code != http.StatusConflict || payload["code"] != "operation_conflict" || payload["error"] != syncReconcileConflictMessage {
		t.Fatalf("concurrent retry code=%d payload=%v", code, payload)
	}
	close(release)
	view = waitSyncReconcileTerminal(t, srv, setup.session)
	if view.Reconcile == nil || view.Reconcile.Status != SyncReconcileStatusOK {
		t.Fatalf("final view = %+v", view.Reconcile)
	}
}

func TestSyncReconcileConcurrentStartupRetryAndPageRead(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	dshPath := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	if err := os.Remove(dshPath); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.runtime.startupSyncReconcile()
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/reconcile-retry", map[string]any{})
	}()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			apiJSONCallGet(t, srv, setup.session, "/api/sync")
		}
	}()
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("concurrent reconcile operations deadlocked")
	}
	view := waitSyncReconcileTerminal(t, srv, setup.session)
	if view.Reconcile == nil || (view.Reconcile.Status != SyncReconcileStatusOK && view.Reconcile.Status != SyncReconcileStatusUnchanged && view.Reconcile.Status != SyncReconcileStatusSkipped) {
		t.Fatalf("concurrent final view = %+v", view.Reconcile)
	}
	if _, err := os.Stat(dshPath); err != nil {
		t.Fatalf("DSH file missing after concurrent run: %v", err)
	}
}
