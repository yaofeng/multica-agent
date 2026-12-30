package web

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func applySyncOperation(t *testing.T, srv *Server, session *http.Cookie, csrf string, targets, contents []string, defaultModel string) map[string]any {
	t.Helper()
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody(targets, contents, defaultModel, ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	token := decodeSyncPreview(t, payload).ConfirmToken
	if token == "" {
		t.Fatalf("preview returned no token: %v", payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	opID, _ := payload["operation_id"].(string)
	if opID == "" {
		t.Fatalf("apply response missing operation_id: %v", payload)
	}
	return waitSyncOperation(t, srv, session, csrf, opID)
}

func startTestKeyBroker(t *testing.T, srv *Server, daemonPID int, configure func(*magpieKeyBroker)) string {
	t.Helper()
	// Keep the socket path short: macOS limits Unix socket paths to 104 bytes.
	dir, err := os.MkdirTemp("/tmp", "mkb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "k.sock")
	srv.runtime.magpieKeyPeerIdentity = func(net.Conn) (magpieKeyPeer, bool) {
		return magpieKeyPeer{PID: os.Getpid(), UID: uint32(os.Getuid())}, true
	}
	srv.runtime.magpieKeyDaemonPID = func() (int, bool) { return daemonPID, true }
	srv.runtime.magpieKeyProcessParent = func(pid int) (int, bool) {
		if pid == os.Getpid() {
			return daemonPID, true
		}
		return 0, false
	}
	broker := newMagpieKeyBroker(srv.runtime, path)
	if configure != nil {
		configure(broker)
	}
	if err := broker.start(); err != nil {
		t.Fatalf("start key broker: %v", err)
	}
	t.Cleanup(broker.close)
	return path
}

func keyAvailabilityByTool(view SyncPageView) map[string]SyncToolKeyView {
	out := make(map[string]SyncToolKeyView, len(view.KeyAvailability))
	for _, item := range view.KeyAvailability {
		out[item.Tool] = item
	}
	return out
}

func readAndReplaceFile(t *testing.T, path, old, replacement string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(raw), old, replacement, 1)
	if updated == string(raw) {
		t.Fatalf("%s did not contain %q", path, old)
	}
	if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestToolKeyRotationBrokerReturnsNewKeyWithoutResync(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	socket := startTestKeyBroker(t, srv, 4242, nil)

	for _, tool := range []string{"dsh", "codex"} {
		response, err := requestMagpieKey(socket, tool)
		if err != nil {
			t.Fatalf("%s initial key request: %v", tool, err)
		}
		if !response.Allowed || response.APIKey != syncTestKey || response.BaseURL != g.target {
			t.Fatalf("%s initial response = %+v", tool, response)
		}
	}

	dshProfile := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	dshGlobal := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
	codexConfig := filepath.Join(env.cfg.Home, ".codex", "config.toml")
	before := map[string][]byte{}
	for _, path := range []string{dshProfile, dshGlobal, codexConfig} {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		before[path] = raw
	}
	stateBefore := mustSyncState(t, srv)
	bindingBefore := stateBefore.Sync.ToolBindings["dsh"]
	if !bindingBefore.Verified || bindingBefore.CredentialVersion <= 0 {
		t.Fatalf("initial dsh binding = %+v", bindingBefore)
	}

	const rotatedKey = "sk-synthetic-rotated-task-key"
	code, payload := apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": rotatedKey,
	})
	if code != http.StatusOK {
		t.Fatalf("rotate save code=%d payload=%v", code, payload)
	}
	stateAfter := mustSyncState(t, srv)
	bindingAfter := stateAfter.Sync.ToolBindings["dsh"]
	if !bindingAfter.Verified || bindingAfter.Mode != ConnectionModeTakeover || bindingAfter.Target != bindingBefore.Target {
		t.Fatalf("rotated dsh binding = %+v", bindingAfter)
	}
	if bindingAfter.CredentialVersion <= bindingBefore.CredentialVersion {
		t.Fatalf("binding credential version did not advance: before=%d after=%d", bindingBefore.CredentialVersion, bindingAfter.CredentialVersion)
	}
	if stateAfter.Sync.Connection == nil || stateAfter.Sync.Connection.CredentialVersion != bindingAfter.CredentialVersion {
		t.Fatalf("sync connection version = %+v binding=%+v", stateAfter.Sync.Connection, bindingAfter)
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	if view.PendingSync {
		t.Fatalf("same-target rotation marked pending: %+v", view)
	}
	availability := keyAvailabilityByTool(view)
	for _, tool := range []string{"dsh", "codex"} {
		if availability[tool].Status != ToolKeyStatusAvailable || !availability[tool].Available {
			t.Fatalf("%s availability after rotation = %+v", tool, availability[tool])
		}
	}

	for _, tool := range []string{"dsh", "codex"} {
		response, err := requestMagpieKey(socket, tool)
		if err != nil {
			t.Fatalf("%s rotated key request: %v", tool, err)
		}
		if !response.Allowed || response.APIKey != rotatedKey || response.APIKey == syncTestKey || response.BaseURL != g.target {
			t.Fatalf("%s rotated response = %+v", tool, response)
		}
	}
	for path, raw := range before {
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(raw) {
			t.Fatalf("%s changed during key rotation; config must not be rewritten", path)
		}
		if strings.Contains(string(after), rotatedKey) {
			t.Fatalf("%s contains the rotated key in plaintext", path)
		}
	}
	rawState := readSyncStateRaw(t, env.cfg.StateFile)
	if strings.Contains(rawState, syncTestKey) || strings.Contains(rawState, rotatedKey) {
		t.Fatal("state.json leaked a Magpie key")
	}

	// The wrapper replaces an inherited/old key with the broker's current key
	// and strips debug output before exec.
	toolDir := t.TempDir()
	fakeCodex := filepath.Join(toolDir, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	envList := []string{
		"PATH=" + toolDir,
		"MAGPIE_API_KEY=" + syncTestKey,
		"MAGPIE_BASE_URL=https://old.example",
		"MULTICA_DEBUG=1",
		MagpieKeySocketEnv + "=" + socket,
	}
	target, argv, childEnv, err := prepareToolWrapper("codex", []string{"--version"}, envList, nil, "")
	if err != nil {
		t.Fatalf("prepareToolWrapper: %v", err)
	}
	if target != fakeCodex || len(argv) == 0 || argv[0] != fakeCodex {
		t.Fatalf("wrapper target=%q argv=%v", target, argv)
	}
	joined := strings.Join(childEnv, "\n")
	if !strings.Contains(joined, "MAGPIE_API_KEY="+rotatedKey) {
		t.Fatalf("wrapper env missing rotated key: %v", childEnv)
	}
	if strings.Contains(joined, syncTestKey) || strings.Contains(joined, "MULTICA_DEBUG") || strings.Contains(joined, "old.example") {
		t.Fatalf("wrapper env retained old key/base/debug: %v", childEnv)
	}
	if !strings.Contains(joined, "MAGPIE_BASE_URL="+g.target) {
		t.Fatalf("wrapper env missing current base: %v", childEnv)
	}

	// A second rotation revokes the previous key immediately without resync.
	const thirdKey = "sk-synthetic-third-task-key"
	code, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": thirdKey,
	})
	if code != http.StatusOK {
		t.Fatalf("second rotate save code=%d payload=%v", code, payload)
	}
	response, err := requestMagpieKey(socket, "dsh")
	if err != nil {
		t.Fatalf("third key request: %v", err)
	}
	if !response.Allowed || response.APIKey != thirdKey || response.APIKey == rotatedKey {
		t.Fatalf("third response = %+v", response)
	}
}

func TestToolKeyAddressMismatchBlocksOnlyAffectedTool(t *testing.T) {
	t.Run("stale Codex MCP address blocks Codex only", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		srv, env := setup.srv, setup.env
		socket := startTestKeyBroker(t, srv, 4242, nil)
		codexConfig := filepath.Join(env.cfg.Home, ".codex", "config.toml")
		readAndReplaceFile(t, codexConfig, g.target+"/mcp/magpie/web-search", "https://old.example/mcp/magpie/web-search")

		view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
		availability := keyAvailabilityByTool(view)
		if availability["dsh"].Status != ToolKeyStatusAvailable || !availability["dsh"].Available {
			t.Fatalf("dsh availability = %+v", availability["dsh"])
		}
		if availability["codex"].Status != ToolKeyStatusVerificationRequired || availability["codex"].Available {
			t.Fatalf("codex availability = %+v", availability["codex"])
		}
		if !strings.Contains(availability["codex"].Detail, "Codex MCP 地址与当前网关不一致") {
			t.Fatalf("codex detail = %q", availability["codex"].Detail)
		}
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); !allowed {
			t.Fatalf("dsh authorize denied: %s", reason)
		}
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); allowed || !strings.Contains(reason, "Codex MCP 地址与当前网关不一致") {
			t.Fatalf("codex authorize allowed=%v reason=%q", allowed, reason)
		}
		dshResponse, err := requestMagpieKey(socket, "dsh")
		if err != nil || !dshResponse.Allowed || dshResponse.APIKey != syncTestKey {
			t.Fatalf("dsh broker response=%+v err=%v", dshResponse, err)
		}
		codexResponse, err := requestMagpieKey(socket, "codex")
		if err != nil {
			t.Fatalf("codex broker request: %v", err)
		}
		if codexResponse.Allowed || codexResponse.APIKey != "" || !strings.Contains(codexResponse.Reason, "Codex MCP 地址与当前网关不一致") {
			t.Fatalf("codex broker response = %+v", codexResponse)
		}

		// A denied wrapper still execs the real tool, but without any key and
		// without falling back to an inherited Compose key.
		toolDir := t.TempDir()
		fakeCodex := filepath.Join(toolDir, "codex")
		if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		target, _, childEnv, err := prepareToolWrapper("codex", nil, []string{
			"PATH=" + toolDir,
			"MAGPIE_API_KEY=" + syncTestKey,
			MagpieKeySocketEnv + "=" + socket,
		}, nil, "")
		if err != nil || target != fakeCodex {
			t.Fatalf("wrapper target=%q err=%v", target, err)
		}
		if joined := strings.Join(childEnv, "\n"); strings.Contains(joined, "MAGPIE_API_KEY") || strings.Contains(joined, syncTestKey) {
			t.Fatalf("denied wrapper leaked a key: %v", childEnv)
		}

		// Re-syncing repairs the address and restores key availability.
		applySyncOperation(t, srv, setup.session, setup.csrf, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base")
		view = decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
		availability = keyAvailabilityByTool(view)
		for _, tool := range []string{"dsh", "codex"} {
			if availability[tool].Status != ToolKeyStatusAvailable || !availability[tool].Available {
				t.Fatalf("%s availability after resync = %+v", tool, availability[tool])
			}
		}
		codexResponse, err = requestMagpieKey(socket, "codex")
		if err != nil || !codexResponse.Allowed || codexResponse.APIKey != syncTestKey {
			t.Fatalf("codex broker response after resync=%+v err=%v", codexResponse, err)
		}
	})

	t.Run("stale DSH model address blocks DSH only", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		srv, env := setup.srv, setup.env
		socket := startTestKeyBroker(t, srv, 4242, nil)
		dshProfile := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		readAndReplaceFile(t, dshProfile, "baseURL: "+g.target, "baseURL: https://old.example")

		view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
		availability := keyAvailabilityByTool(view)
		if availability["dsh"].Status != ToolKeyStatusVerificationRequired || availability["dsh"].Available {
			t.Fatalf("dsh availability = %+v", availability["dsh"])
		}
		if !strings.Contains(availability["dsh"].Detail, "DSH 模型地址与当前网关不一致") {
			t.Fatalf("dsh detail = %q", availability["dsh"].Detail)
		}
		if availability["codex"].Status != ToolKeyStatusAvailable || !availability["codex"].Available {
			t.Fatalf("codex availability = %+v", availability["codex"])
		}
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); allowed || !strings.Contains(reason, "DSH 模型地址与当前网关不一致") {
			t.Fatalf("dsh authorize allowed=%v reason=%q", allowed, reason)
		}
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); !allowed {
			t.Fatalf("codex authorize denied: %s", reason)
		}
		dshResponse, err := requestMagpieKey(socket, "dsh")
		if err != nil {
			t.Fatalf("dsh broker request: %v", err)
		}
		if dshResponse.Allowed || dshResponse.APIKey != "" {
			t.Fatalf("dsh broker response = %+v", dshResponse)
		}
		codexResponse, err := requestMagpieKey(socket, "codex")
		if err != nil || !codexResponse.Allowed || codexResponse.APIKey != syncTestKey {
			t.Fatalf("codex broker response=%+v err=%v", codexResponse, err)
		}
	})
}

func TestToolKeySyncFailureBlocksFailedTool(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	socket := startTestKeyBroker(t, srv, 4242, nil)

	dshProfile := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	dshGlobal := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
	codexConfig := filepath.Join(env.cfg.Home, ".codex", "config.toml")
	for _, path := range []string{dshProfile, dshGlobal, codexConfig} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	srv.runtime.syncFileRename = func(oldPath, newPath string) error {
		if strings.Contains(filepath.ToSlash(newPath), ".codex/") {
			return fmt.Errorf("injected codex rename failure")
		}
		return os.Rename(oldPath, newPath)
	}
	op := applySyncOperation(t, srv, setup.session, setup.csrf, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base")
	result, _ := op["result"].(map[string]any)
	targets, _ := result["targets"].([]any)
	byTool := map[string]map[string]any{}
	for _, raw := range targets {
		item, _ := raw.(map[string]any)
		byTool[item["tool"].(string)] = item
	}
	if byTool["dsh"]["result"] != "written" {
		t.Fatalf("dsh result = %v", byTool["dsh"])
	}
	if byTool["codex"]["result"] == "written" || byTool["codex"]["result"] == "unchanged" {
		t.Fatalf("codex result = %v", byTool["codex"])
	}
	if byTool["dsh"]["key_status"] != ToolKeyStatusAvailable || byTool["codex"]["key_status"] != ToolKeyStatusBlocked {
		t.Fatalf("key statuses dsh=%v codex=%v", byTool["dsh"]["key_status"], byTool["codex"]["key_status"])
	}
	state := mustSyncState(t, srv)
	dshBinding := state.Sync.ToolBindings["dsh"]
	codexBinding := state.Sync.ToolBindings["codex"]
	if !dshBinding.Verified {
		t.Fatalf("dsh binding = %+v", dshBinding)
	}
	if codexBinding.Verified || codexBinding.Reason == "" {
		t.Fatalf("codex binding = %+v", codexBinding)
	}
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); !allowed {
		t.Fatalf("dsh authorize denied: %s", reason)
	}
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); allowed || !strings.Contains(reason, "上次同步未完成或回读未通过") {
		t.Fatalf("codex authorize allowed=%v reason=%q", allowed, reason)
	}
	dshResponse, err := requestMagpieKey(socket, "dsh")
	if err != nil || !dshResponse.Allowed || dshResponse.APIKey != syncTestKey {
		t.Fatalf("dsh broker response=%+v err=%v", dshResponse, err)
	}
	codexResponse, err := requestMagpieKey(socket, "codex")
	if err != nil {
		t.Fatalf("codex broker request: %v", err)
	}
	if codexResponse.Allowed || codexResponse.APIKey != "" {
		t.Fatalf("codex broker response = %+v", codexResponse)
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
	availability := keyAvailabilityByTool(view)
	if availability["dsh"].Status != ToolKeyStatusAvailable || availability["codex"].Status != ToolKeyStatusBlocked {
		t.Fatalf("availability dsh=%+v codex=%+v", availability["dsh"], availability["codex"])
	}
}

func TestToolKeyPreWriteConnectionIsNotTrusted(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	socket := startTestKeyBroker(t, srv, 4242, nil)

	// Remove only DSH so the sync writes DSH while Codex's config stays valid.
	// During the write both selected bindings must be unverified, so Codex's
	// still-matching file cannot be used with the pre-written sync.connection.
	dshProfile := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	dshGlobal := filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")
	for _, path := range []string{dshProfile, dshGlobal} {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	srv.runtime.syncFileRename = func(oldPath, newPath string) error {
		if strings.Contains(filepath.ToSlash(newPath), ".dsh/") {
			once.Do(func() {
				close(entered)
				<-release
			})
		}
		return os.Rename(oldPath, newPath)
	}
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	code, payload := syncPreviewCall(t, srv, setup.session, setup.csrf, syncBody([]string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	token := decodeSyncPreview(t, payload).ConfirmToken
	code, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	opID := payload["operation_id"].(string)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("sync never reached DSH rename")
	}
	state := mustSyncState(t, srv)
	if state.Sync.Connection == nil || state.Sync.Connection.Mode != ConnectionModeTakeover {
		t.Fatalf("pre-write sync connection = %+v", state.Sync.Connection)
	}
	for _, tool := range []string{"dsh", "codex"} {
		binding, ok := state.Sync.ToolBindings[tool]
		if !ok || binding.Verified {
			t.Fatalf("%s pre-write binding = %+v ok=%v", tool, binding, ok)
		}
	}
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); allowed || !strings.Contains(reason, "上次同步未完成或回读未通过") {
		t.Fatalf("codex authorize during pending sync allowed=%v reason=%q", allowed, reason)
	}
	close(release)
	op := waitSyncOperation(t, srv, setup.session, setup.csrf, opID)
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
	state = mustSyncState(t, srv)
	for _, tool := range []string{"dsh", "codex"} {
		if binding := state.Sync.ToolBindings[tool]; !binding.Verified {
			t.Fatalf("%s final binding = %+v", tool, binding)
		}
	}
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); !allowed {
		t.Fatalf("codex authorize after sync denied: %s", reason)
	}
	codexResponse, err := requestMagpieKey(socket, "codex")
	if err != nil || !codexResponse.Allowed || codexResponse.APIKey != syncTestKey {
		t.Fatalf("codex broker response after sync=%+v err=%v", codexResponse, err)
	}
}

func TestToolKeyStateWriteFailureKeepsBindingsBlocked(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv, env := setup.srv, setup.env
	socket := startTestKeyBroker(t, srv, 4242, nil)

	// Force a write so the post-apply state update is attempted.
	dshProfile := filepath.Join(env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	if err := os.Remove(dshProfile); err != nil {
		t.Fatal(err)
	}
	code, payload := syncPreviewCall(t, srv, setup.session, setup.csrf, syncBody([]string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	token := decodeSyncPreview(t, payload).ConfirmToken
	writes := 0
	srv.runtime.store.beforeWriteState = func(*State) error {
		writes++
		if writes >= 2 {
			return fmt.Errorf("injected post-apply state write failure")
		}
		return nil
	}
	code, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, setup.session, setup.csrf, payload["operation_id"].(string))
	if op["status"] != "done" || !strings.Contains(fmt.Sprint(op["message"]), "结果未能写入状态存储") {
		t.Fatalf("operation = %v", op)
	}
	state := mustSyncState(t, srv)
	for _, tool := range []string{"dsh", "codex"} {
		binding := state.Sync.ToolBindings[tool]
		if binding.Verified {
			t.Fatalf("%s binding was marked verified despite failed state write: %+v", tool, binding)
		}
	}
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); allowed || !strings.Contains(reason, "上次同步未完成或回读未通过") {
		t.Fatalf("dsh authorize allowed=%v reason=%q", allowed, reason)
	}
	response, err := requestMagpieKey(socket, "codex")
	if err != nil {
		t.Fatalf("codex broker request: %v", err)
	}
	if response.Allowed || response.APIKey != "" {
		t.Fatalf("codex broker response = %+v", response)
	}
}

func TestToolKeyInheritedRestoreDisabledAndDecryptFailure(t *testing.T) {
	t.Run("inherited mode verifies addresses and blocks stale config", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		applySyncOperation(t, srv, session, csrf, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base")
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); !allowed {
			t.Fatalf("inherited dsh authorize denied: %s", reason)
		}
		codexConfig := filepath.Join(env.cfg.Home, ".codex", "config.toml")
		readAndReplaceFile(t, codexConfig, g.target+"/v1", "https://old.example/v1")
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); allowed || !strings.Contains(reason, "继承配置地址尚未核验通过") {
			t.Fatalf("inherited stale codex authorize allowed=%v reason=%q", allowed, reason)
		}
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); !allowed {
			t.Fatalf("inherited dsh authorize denied after codex drift: %s", reason)
		}
	})

	t.Run("disabled and restored inherited never fall back to Compose", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		srv, env := setup.srv, setup.env
		socket := startTestKeyBroker(t, srv, 4242, nil)
		_, payload := apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
		token, _ := payload["confirm_token"].(string)
		code, payload := apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
		if code != http.StatusOK {
			t.Fatalf("clear code=%d payload=%v", code, payload)
		}
		for _, tool := range []string{"dsh", "codex"} {
			if _, _, allowed, _ := srv.runtime.authorizeToolKey(tool, false); allowed {
				t.Fatalf("disabled %s authorize allowed", tool)
			}
			response, err := requestMagpieKey(socket, tool)
			if err != nil {
				t.Fatalf("disabled %s broker request: %v", tool, err)
			}
			if response.Allowed || response.APIKey != "" {
				t.Fatalf("disabled %s broker response = %+v", tool, response)
			}
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
		for _, item := range view.KeyAvailability {
			if item.Status != ToolKeyStatusBlocked || item.Available {
				t.Fatalf("disabled availability = %+v", item)
			}
		}

		// Restoring inherited mode re-verifies the existing files against the
		// Compose target before handing out the Compose key.
		_, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/magpie/connection/restore/confirm", map[string]any{})
		token, _ = payload["confirm_token"].(string)
		code, payload = apiJSONCall(t, srv, setup.session, setup.csrf, http.MethodPost, "/api/magpie/connection/restore", map[string]any{"confirm_token": token})
		if code != http.StatusOK {
			t.Fatalf("restore code=%d payload=%v", code, payload)
		}
		deadline := time.Now().Add(3 * time.Second)
		for {
			page := srv.runtime.magpiePageView()
			if page.StartupRender == nil || (page.StartupRender.Status != "running" && page.StartupRender.Status != "pending") {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("restore startup auto-config did not finish: %+v", page.StartupRender)
			}
			time.Sleep(10 * time.Millisecond)
		}
		state := mustSyncState(t, srv)
		if len(state.Sync.ToolBindings) != 0 {
			t.Fatalf("restore kept bindings: %+v", state.Sync.ToolBindings)
		}
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); !allowed {
			t.Fatalf("restored inherited dsh authorize denied: %s", reason)
		}
		codexConfig := filepath.Join(env.cfg.Home, ".codex", "config.toml")
		readAndReplaceFile(t, codexConfig, g.target+"/v1", "https://old.example/v1")
		if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); allowed || !strings.Contains(reason, "继承配置地址尚未核验通过") {
			t.Fatalf("restored stale codex authorize allowed=%v reason=%q", allowed, reason)
		}
	})

	t.Run("credential decrypt failure blocks without Compose fallback", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
		srv, env := setup.srv, setup.env
		socket := startTestKeyBroker(t, srv, 4242, nil)
		corruptMagpieCredentialCiphertext(t, env.cfg.StateFile)
		if _, err := srv.runtime.store.Snapshot(); err == nil {
			t.Fatal("tampered state snapshot unexpectedly succeeded")
		}
		for _, tool := range []string{"dsh", "codex"} {
			if _, _, allowed, _ := srv.runtime.authorizeToolKey(tool, false); allowed {
				t.Fatalf("decrypt failure %s authorize allowed", tool)
			}
			response, err := requestMagpieKey(socket, tool)
			if err != nil {
				t.Fatalf("decrypt failure %s broker request: %v", tool, err)
			}
			if response.Allowed || response.APIKey != "" {
				t.Fatalf("decrypt failure %s broker response = %+v", tool, response)
			}
		}
		view := decodeSyncPage(t, apiJSONCallGet(t, srv, setup.session, "/api/sync"))
		for _, item := range view.KeyAvailability {
			if item.Status != ToolKeyStatusBlocked || item.Available {
				t.Fatalf("decrypt failure availability = %+v", item)
			}
		}
	})
}

func corruptMagpieCredentialCiphertext(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	credentials, _ := document["credentials"].(map[string]any)
	corrupted := false
	for _, rawEnvelope := range credentials {
		envelope, _ := rawEnvelope.(map[string]any)
		if envelope["service"] != ServiceMagpie {
			continue
		}
		envelope["ciphertext"] = "AAAA"
		corrupted = true
	}
	if !corrupted {
		t.Fatal("no Magpie credential envelope found in state")
	}
	updated, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, updated, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestToolKeyUpgradeAdoptionAndBindingValidation(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv := setup.srv

	// Simulate an upgraded deployment: confirmed sync.connection exists but
	// no per-tool binding was persisted yet.
	mutateSyncState(t, srv, func(state *State) error {
		state.Sync.ToolBindings = nil
		return nil
	})
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); !allowed {
		t.Fatalf("upgrade adoption authorize denied: %s", reason)
	}
	state := mustSyncState(t, srv)
	if len(state.Sync.ToolBindings) != 0 {
		t.Fatalf("adopt=false wrote bindings: %+v", state.Sync.ToolBindings)
	}
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", true); !allowed {
		t.Fatalf("upgrade adoption with adopt=true denied: %s", reason)
	}
	state = mustSyncState(t, srv)
	binding, ok := state.Sync.ToolBindings["dsh"]
	if !ok || !binding.Verified || binding.Mode != ConnectionModeTakeover || binding.Target != state.Connections.Magpie.Saved.Target {
		t.Fatalf("adopted binding = %+v ok=%v", binding, ok)
	}

	// A binding for another target is not trusted even if the file happens to
	// match the current target.
	mutateSyncState(t, srv, func(state *State) error {
		other, err := ParseCredentialTarget("https://other.example")
		if err != nil {
			return err
		}
		state.Sync.ToolBindings["dsh"] = ToolBinding{
			Tool: "dsh", Mode: ConnectionModeTakeover, Target: other,
			CredentialVersion: state.Connections.Magpie.Saved.CredentialVersion, Verified: true,
		}
		return nil
	})
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); allowed || !strings.Contains(reason, "网关地址或模式已变化") {
		t.Fatalf("wrong-target binding authorize allowed=%v reason=%q", allowed, reason)
	}
	resolved, failure := srv.runtime.magpieResolveBinding(mustSyncState(t, srv))
	if failure != nil {
		t.Fatalf("resolve binding: %+v", failure)
	}
	eval := srv.runtime.evaluateToolKey(mustSyncState(t, srv), resolved, nil, "dsh")
	if eval.Status != ToolKeyStatusVerificationRequired || eval.Available {
		t.Fatalf("wrong-target evaluation = %+v", eval)
	}

	// An unverified binding blocks even when the live file matches.
	mutateSyncState(t, srv, func(state *State) error {
		binding := state.Sync.ToolBindings["dsh"]
		binding.Target = state.Connections.Magpie.Saved.Target
		binding.Verified = false
		binding.Reason = "上次同步未完成"
		state.Sync.ToolBindings["dsh"] = binding
		return nil
	})
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); allowed || !strings.Contains(reason, "上次同步未完成") {
		t.Fatalf("unverified binding authorize allowed=%v reason=%q", allowed, reason)
	}
	eval = srv.runtime.evaluateToolKey(mustSyncState(t, srv), resolved, nil, "dsh")
	if eval.Status != ToolKeyStatusBlocked || eval.Available {
		t.Fatalf("unverified evaluation = %+v", eval)
	}

	// A verified binding still requires live address verification.
	mutateSyncState(t, srv, func(state *State) error {
		binding := state.Sync.ToolBindings["dsh"]
		binding.Verified = true
		binding.Reason = ""
		state.Sync.ToolBindings["dsh"] = binding
		return nil
	})
	dshProfile := filepath.Join(setup.env.cfg.Home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	readAndReplaceFile(t, dshProfile, "baseURL: "+g.target, "baseURL: https://old.example")
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("dsh", false); allowed || !strings.Contains(reason, "DSH 模型地址与当前网关不一致") {
		t.Fatalf("drifted verified binding authorize allowed=%v reason=%q", allowed, reason)
	}
	eval = srv.runtime.evaluateToolKey(mustSyncState(t, srv), resolved, nil, "dsh")
	if eval.Status != ToolKeyStatusVerificationRequired || eval.Available {
		t.Fatalf("drifted evaluation = %+v", eval)
	}

	// Without an adoptable confirmed scope, live verification alone is not
	// enough to hand out a key.
	mutateSyncState(t, srv, func(state *State) error {
		state.Sync.ToolBindings = nil
		state.Sync.Connection = nil
		return nil
	})
	if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); allowed || !strings.Contains(reason, "尚未完成同步回读验证") {
		t.Fatalf("unconfirmed scope authorize allowed=%v reason=%q", allowed, reason)
	}
	eval = srv.runtime.evaluateToolKey(mustSyncState(t, srv), resolved, nil, "codex")
	if eval.Status != ToolKeyStatusVerificationRequired || eval.Available {
		t.Fatalf("unconfirmed evaluation = %+v", eval)
	}
}

func TestReconcileToolBindingsOnConnectionChange(t *testing.T) {
	target, err := ParseCredentialTarget("https://magpie.example")
	if err != nil {
		t.Fatal(err)
	}
	other, err := ParseCredentialTarget("https://other.example")
	if err != nil {
		t.Fatal(err)
	}
	state := State{Sync: SyncState{
		Connection: &SyncConnectionBinding{Mode: ConnectionModeTakeover, Target: target, CredentialVersion: 1},
		ToolBindings: map[string]ToolBinding{
			"dsh":   {Tool: "dsh", Mode: ConnectionModeTakeover, Target: target, CredentialVersion: 1, Verified: true},
			"codex": {Tool: "codex", Mode: ConnectionModeTakeover, Target: target, CredentialVersion: 1, Verified: true},
		},
	}}
	previous := ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: &ConnectionRecord{Target: target, CredentialVersion: 1}}
	rotated := ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: &ConnectionRecord{Target: target, CredentialVersion: 2}}
	reconcileToolBindingsOnConnectionChange(&state, previous, rotated)
	for _, tool := range []string{"dsh", "codex"} {
		binding := state.Sync.ToolBindings[tool]
		if !binding.Verified || binding.CredentialVersion != 2 || binding.Target != target {
			t.Fatalf("rotated %s binding = %+v", tool, binding)
		}
	}
	if state.Sync.Connection.CredentialVersion != 2 {
		t.Fatalf("rotated sync connection = %+v", state.Sync.Connection)
	}

	changed := ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: &ConnectionRecord{Target: other, CredentialVersion: 3}}
	reconcileToolBindingsOnConnectionChange(&state, rotated, changed)
	if len(state.Sync.ToolBindings) != 0 {
		t.Fatalf("target change kept bindings: %+v", state.Sync.ToolBindings)
	}

	state.Sync.ToolBindings = map[string]ToolBinding{"dsh": {Tool: "dsh", Mode: ConnectionModeTakeover, Target: other, Verified: true}}
	inherited := ServiceConnectionState{Mode: ConnectionModeInherited}
	reconcileToolBindingsOnConnectionChange(&state, changed, inherited)
	if len(state.Sync.ToolBindings) != 0 {
		t.Fatalf("mode change kept bindings: %+v", state.Sync.ToolBindings)
	}
}

func TestDaemonEnvironmentInjectsWrappersAndStripsRawMagpie(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		Home:                home,
		HarnessDir:          filepath.Join(home, ".local", "share", "multica-harness"),
		CodexWrapperPath:    "/opt/multica/codex-wrapper",
		DSHWrapperPath:      "/opt/multica/dsh-wrapper",
		MagpieKeySocketPath: "/run/multica/key.sock",
		Environ: func() []string {
			return []string{
				"PATH=/usr/bin:/bin",
				"MAGPIE_API_KEY=sk-compose-key",
				"MAGPIE_BASE_URL=https://compose.example",
				"MULTICA_DEBUG=1",
				"MULTICA_CODEX_PATH=/old/codex",
				"MULTICA_DSH_PATH=/old/dsh",
				"MULTICA_WARM_POOL=1",
				MagpieKeySocketEnv + "=/old/key.sock",
				"MULTICA_TOKEN=secret-token",
				"MULTICA_SERVER_URL=https://inherited.example",
				"MULTICA_WORKSPACE_ID=ws-1",
			}
		},
	}
	target, err := ParseCredentialTarget("https://effective.example")
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{ConnectionModeTakeover, ConnectionModeInherited, ConnectionModeDisabled} {
		env := daemonEnvironment(cfg, mode, target)
		joined := strings.Join(env, "\n")
		for _, forbidden := range []string{
			"sk-compose-key", "https://compose.example", "MULTICA_DEBUG", "/old/codex", "/old/dsh",
			"MULTICA_WARM_POOL=1", "/old/key.sock",
		} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("%s daemon env retained %q: %v", mode, forbidden, env)
			}
		}
		for _, required := range []string{
			"MULTICA_WARM_POOL=0",
			"MULTICA_CODEX_PATH=/opt/multica/codex-wrapper",
			"MULTICA_DSH_PATH=/opt/multica/dsh-wrapper",
			MagpieKeySocketEnv + "=/run/multica/key.sock",
		} {
			if !strings.Contains(joined, required) {
				t.Fatalf("%s daemon env missing %q: %v", mode, required, env)
			}
		}
		harnessBin := filepath.Join(home, ".local", "share", "multica-harness", "bin")
		if got := environmentValue(env, "PATH"); !strings.HasPrefix(got, harnessBin+string(os.PathListSeparator)) {
			t.Fatalf("%s daemon env PATH missing harness bin first: %q", mode, got)
		}
		switch mode {
		case ConnectionModeTakeover:
			if !strings.Contains(joined, "MULTICA_SERVER_URL=https://effective.example") || strings.Contains(joined, "MULTICA_TOKEN") || strings.Contains(joined, "MULTICA_WORKSPACE_ID") {
				t.Fatalf("takeover daemon env = %v", env)
			}
		case ConnectionModeInherited:
			if !strings.Contains(joined, "MULTICA_SERVER_URL=https://inherited.example") || !strings.Contains(joined, "MULTICA_TOKEN=secret-token") {
				t.Fatalf("inherited daemon env = %v", env)
			}
		case ConnectionModeDisabled:
			if strings.Contains(joined, "MULTICA_SERVER_URL") || strings.Contains(joined, "MULTICA_TOKEN") || strings.Contains(joined, "MULTICA_WORKSPACE_ID") {
				t.Fatalf("disabled daemon env = %v", env)
			}
		}
	}
}

func TestDockerfileInstallsToolWrapperSymlinks(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "Dockerfile"))
	if err != nil {
		t.Skipf("Dockerfile unavailable: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"ln -sf runtime-manager /usr/local/bin/multica-codex-wrapper",
		"ln -sf runtime-manager /usr/local/bin/multica-dsh-wrapper",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("Dockerfile missing %q", want)
		}
	}
}
