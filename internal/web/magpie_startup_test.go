package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func seedStartupCodexCatalog(t *testing.T, home string) {
	t.Helper()
	dir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	catalog := "{\n  \"models\": [\n    {\"slug\": \"user/current\", \"display_name\": \"User Current\"}\n  ]\n}\n"
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(catalog), 0o644); err != nil {
		t.Fatal(err)
	}
}

func seedStartupClaudeFiles(t *testing.T, home string) ([]byte, []byte) {
	t.Helper()
	settings := []byte("{\n  \"env\": {\"KEEP_ME\": \"yes\", \"ANTHROPIC_AUTH_TOKEN\": \"keep-plaintext\"}\n}\n")
	user := []byte("{\n  \"mcpServers\": {\"user-mcp\": {\"type\": \"stdio\", \"command\": \"user-mcp\"}}\n}\n")
	if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), settings, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".claude.json"), user, 0o600); err != nil {
		t.Fatal(err)
	}
	return settings, user
}

func startupEnvFor(target, key, model string) func(string) string {
	return func(name string) string {
		switch name {
		case "MAGPIE_BASE_URL":
			return target
		case "MAGPIE_API_KEY":
			return key
		case "MAGPIE_DEFAULT_MODEL":
			return model
		default:
			return ""
		}
	}
}

func TestMagpieStartupInheritedRendersToolsSkipsClaudeAndShowsNotes(t *testing.T) {
	var fail atomic.Bool
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if fail.Load() {
			magpieWriteJSON(w, http.StatusInternalServerError, `{"error":"gateway failure"}`)
			return
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	key := "sk-synthetic-startup-key-tail-987654321"
	srv, env := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target+"/v1/", key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	settingsBefore, userBefore := seedStartupClaudeFiles(t, env.cfg.Home)

	srv.runtime.startupMagpieRender()

	requests := rg.requestSnapshot()
	if len(requests) != 1 || requests[0].Path != "/v1/models" {
		t.Fatalf("startup gateway requests = %+v", requests)
	}
	if len(requests[0].Authorization) != 1 || requests[0].Authorization[0] != "Bearer "+key {
		t.Fatalf("startup authorization = %+v", requests[0].Authorization)
	}
	settingsAfter, err := os.ReadFile(filepath.Join(env.cfg.Home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	userAfter, err := os.ReadFile(filepath.Join(env.cfg.Home, ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(settingsAfter, settingsBefore) {
		t.Fatalf("Claude settings changed on startup:\n%s", settingsAfter)
	}
	if !bytes.Equal(userAfter, userBefore) {
		t.Fatalf("Claude user config changed on startup:\n%s", userAfter)
	}
	codexConfig, err := os.ReadFile(filepath.Join(env.cfg.Home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(codexConfig), rg.target) {
		t.Fatalf("Codex configuration was not rendered:\n%s", codexConfig)
	}

	view := srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "success" || view.StartupRender.Failure != nil {
		t.Fatalf("startup render view = %+v", view.StartupRender)
	}
	if !view.ClaudeStartupSkipped || view.ClaudeStartupText != MagpieClaudeStartupSkipText {
		t.Fatalf("Claude startup note = %+v", view)
	}
	session, _ := newBAPISession(t, srv)
	page := pageHTML(t, srv, session)
	for _, want := range []string{
		"使用环境配置", MagpieClaudeStartupSkipText, `<a href="/sync">工具同步</a>`,
		"已按环境变量自动配置工具",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("Magpie page missing %q", want)
		}
	}
	overviewPayload := apiJSONCallGet(t, srv, session, "/api/overview")
	raw, _ := json.Marshal(overviewPayload["magpie"])
	var card OverviewMagpie
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	if card.State != MagpieStateInherited || card.Label != "使用环境配置" || card.Action == "" || card.Href != "/magpie" {
		t.Fatalf("overview Magpie card = %+v", card)
	}
	if card.StartupRender == nil || card.StartupRender.Status != "success" {
		t.Fatalf("overview startup render = %+v", card.StartupRender)
	}
	rec := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("overview status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `data-magpie-card`) || !strings.Contains(rec.Body.String(), "使用环境配置") {
		t.Fatal("overview page missing Magpie card")
	}
	combined := page + rec.Body.String() + env.stderr.String() + env.stdout.String()
	if strings.Contains(combined, "987654321") {
		t.Fatal("Magpie key tail leaked into page, overview or logs")
	}
}

func TestMagpieStartupInvalidEnvAddressUsesRendererWarning(t *testing.T) {
	key := "sk-synthetic-startup-invalid-key-tail-112233445"
	srv, env := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{"https://invalid.example"}
		env.cfg.Env = startupEnvFor("ftp://magpie.invalid/v1", key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
	})

	srv.runtime.startupMagpieRender()

	view := srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "failed" || view.StartupRender.Failure == nil {
		t.Fatalf("invalid address startup render view = %+v", view.StartupRender)
	}
	reason := view.StartupRender.Failure.Reason
	if !strings.Contains(reason, "invalid MAGPIE_BASE_URL") || !strings.Contains(reason, "URL scheme must be http or https") {
		t.Fatalf("invalid address failure did not come from renderer warning: %q", reason)
	}
	if strings.Contains(reason, "112233445") {
		t.Fatalf("invalid address failure leaked key tail: %q", reason)
	}
	for _, rel := range []string{".codex/config.toml", ".dsh/cordis.patch.yml", ".claude/settings.json", ".claude.json"} {
		if _, err := os.Stat(filepath.Join(env.cfg.Home, rel)); !os.IsNotExist(err) {
			t.Errorf("invalid address startup wrote %s (err=%v)", rel, err)
		}
	}
	session, _ := newBAPISession(t, srv)
	page := pageHTML(t, srv, session)
	if !strings.Contains(page, "启动自动配置失败") || !strings.Contains(page, "invalid MAGPIE_BASE_URL") {
		t.Fatal("Magpie page did not show renderer warning as startup failure")
	}
	if strings.Contains(page, "112233445") {
		t.Fatal("Magpie page leaked key tail")
	}
}

func countServiceCredentials(state State, service string) int {
	count := 0
	for _, envelope := range state.Credentials {
		if envelope.Service == service {
			count++
		}
	}
	return count
}

func TestMagpieStartupReconcilesPendingDeleteCredentials(t *testing.T) {
	for _, targetMode := range []string{ConnectionModeDisabled, ConnectionModeInherited} {
		t.Run(targetMode, func(t *testing.T) {
			g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
			srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
				env.cfg.AllowedTargets = []string{g.target}
				env.cfg.Env = func(string) string { return "" }
			})
			session, csrf := newBAPISession(t, srv)
			for _, key := range []string{"sk-synthetic-pending-key-1", "sk-synthetic-pending-key-2"} {
				code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
					"target": g.target, "api_key": key,
				})
				if code != http.StatusOK {
					t.Fatalf("save code=%d payload=%v", code, payload)
				}
			}
			snapshot, err := srv.runtime.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if snapshot.Connections.Magpie.Mode != ConnectionModeTakeover {
				t.Fatalf("pre-pending Magpie mode = %q", snapshot.Connections.Magpie.Mode)
			}
			if count := countServiceCredentials(snapshot, ServiceMagpie); count < 2 {
				t.Fatalf("pre-pending Magpie key envelopes = %d, want >= 2", count)
			}
			baseline := snapshot.Revision
			pending := RuntimeModePending{
				Version:           RuntimeModePendingVersion,
				Service:           ServiceMagpie,
				BaselineRevision:  baseline,
				TargetRevision:    baseline + 1,
				Mode:              targetMode,
				Snapshot:          ServiceConnectionState{Mode: targetMode},
				DeleteCredentials: true,
			}
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
				t.Fatal(err)
			}
			srv.Close()

			restarted, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			if recovery := restarted.runtime.recoveryErr(); recovery != nil {
				t.Fatalf("restart recovery = %v", recovery)
			}
			if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
				t.Fatalf("pending after restart exists=%v err=%v", exists, loadErr)
			}
			marker, exists, err := LoadTakeoverMarker(paths.Marker)
			if err != nil || !exists {
				t.Fatalf("marker exists=%v err=%v", exists, err)
			}
			mode, err := RuntimeServiceMode(marker, exists, ServiceMagpie)
			if err != nil || mode != targetMode {
				t.Fatalf("marker Magpie mode = %q err=%v, want %q", mode, err, targetMode)
			}
			after, err := restarted.runtime.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if after.Revision < pending.TargetRevision {
				t.Fatalf("state revision = %d, want >= %d", after.Revision, pending.TargetRevision)
			}
			if after.Connections.Magpie.Mode != targetMode || after.Connections.Magpie.Saved != nil || after.Connections.Magpie.Effective != nil {
				t.Fatalf("reconciled Magpie connection = %+v", after.Connections.Magpie)
			}
			if count := countServiceCredentials(after, ServiceMagpie); count != 0 {
				t.Fatalf("reconciled state retained %d Magpie credential record(s)", count)
			}
			for id := range after.Credentials {
				t.Errorf("reconciled state retained credential record %s", id)
			}
			view := restarted.runtime.magpiePageView()
			if targetMode == ConnectionModeDisabled {
				if view.Status.State != MagpieStateDisabled || view.Status.Label != "已停用" {
					t.Fatalf("reconciled disabled view = %+v", view.Status)
				}
			} else if view.Status.State != MagpieStateUnconfigured || view.Status.Label != "未配置 Magpie" {
				t.Fatalf("reconciled inherited view = %+v", view.Status)
			}
		})
	}
}

func TestMagpieStartupModeAndRecoveryDecisions(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	key := "sk-synthetic-startup-mode-key"

	assertNoToolWrites := func(t *testing.T, home string) {
		t.Helper()
		for _, rel := range []string{".codex/config.toml", ".codex/models.json", ".dsh/cordis.patch.yml", ".claude/settings.json", ".claude.json"} {
			if _, err := os.Stat(filepath.Join(home, rel)); !os.IsNotExist(err) {
				t.Errorf("unexpected tool write %s (err=%v)", rel, err)
			}
		}
	}

	t.Run("unconfigured", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = func(string) string { return "" }
			seedStartupCodexCatalog(t, env.cfg.Home)
		})
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("unconfigured startup contacted gateway")
		}
		view := srv.runtime.magpiePageView()
		if view.Status.State != MagpieStateUnconfigured || view.Status.Label != "未配置 Magpie" {
			t.Fatalf("unconfigured view = %+v", view.Status)
		}
		session, _ := newBAPISession(t, srv)
		raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
		var card OverviewMagpie
		_ = json.Unmarshal(raw, &card)
		if card.State != MagpieStateUnconfigured || card.Label != "未配置 Magpie" || card.Action != "配置" || card.Href != "/magpie" {
			t.Fatalf("unconfigured card = %+v", card)
		}
		if _, err := os.Stat(filepath.Join(env.cfg.Home, ".codex", "config.toml")); !os.IsNotExist(err) {
			t.Fatalf("unconfigured startup wrote Codex config: %v", err)
		}
	})

	t.Run("takeover skips render and writes nothing", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
		})
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": key,
		})
		if code != http.StatusOK {
			t.Fatalf("save code=%d payload=%v", code, payload)
		}
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("takeover startup contacted gateway")
		}
		assertNoToolWrites(t, env.cfg.Home)
		page := pageHTML(t, srv, session)
		if !strings.Contains(page, MagpieTakeoverNoScopeText) {
			t.Fatalf("takeover page missing no-scope note")
		}
		if strings.Contains(page, MagpieClaudeStartupSkipText) {
			t.Fatal("takeover page showed startup Claude skip note")
		}
		raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
		var card OverviewMagpie
		_ = json.Unmarshal(raw, &card)
		if card.State != MagpieStateTakeover || card.Label != "已接管" || !card.KeyConfigured || card.KeyLabel != "密钥已配置" || card.Href != "/magpie" || card.NoSyncScopeText != MagpieTakeoverNoScopeText {
			t.Fatalf("takeover card = %+v", card)
		}
		overview := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
		if !strings.Contains(overview, MagpieTakeoverNoScopeText) {
			t.Fatal("overview takeover card missing no-scope note")
		}
	})

	t.Run("disabled skips render and writes nothing", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
		})
		session, csrf := newBAPISession(t, srv)
		_, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
		token, _ := confirm["confirm_token"].(string)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
		if code != http.StatusOK {
			t.Fatalf("clear code=%d payload=%v", code, payload)
		}
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("disabled startup contacted gateway")
		}
		assertNoToolWrites(t, env.cfg.Home)
		raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
		var card OverviewMagpie
		_ = json.Unmarshal(raw, &card)
		if card.State != MagpieStateDisabled || card.Label != "已停用" || card.Action != "恢复继承配置" || card.Href != "/magpie" {
			t.Fatalf("disabled card = %+v", card)
		}
	})

	t.Run("shared pending journal blocks startup without render", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
		})
		paths := RuntimeContractForHome(env.cfg.Home)
		snapshot, err := srv.runtime.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		pending := RuntimeModePending{
			Version:           RuntimeModePendingVersion,
			Service:           ServiceMagpie,
			BaselineRevision:  snapshot.Revision,
			TargetRevision:    snapshot.Revision + 1,
			Mode:              ConnectionModeDisabled,
			Snapshot:          ServiceConnectionState{Mode: ConnectionModeDisabled},
			DeleteCredentials: true,
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("startup render contacted gateway while mode.pending existed")
		}
		assertNoToolWrites(t, env.cfg.Home)
		session, _ := newBAPISession(t, srv)
		raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
		var card OverviewMagpie
		_ = json.Unmarshal(raw, &card)
		if card.State != MagpieStateRecovery || card.Label != "需人工恢复" {
			t.Fatalf("pending overview card = %+v", card)
		}
		if err := os.Remove(paths.Pending); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("corrupt marker enters manual recovery without render", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
		})
		paths := RuntimeContractForHome(env.cfg.Home)
		if err := os.WriteFile(paths.Marker, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("corrupt marker startup contacted gateway")
		}
		assertNoToolWrites(t, env.cfg.Home)
		session, _ := newBAPISession(t, srv)
		raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
		var card OverviewMagpie
		_ = json.Unmarshal(raw, &card)
		if card.State != MagpieStateRecovery || card.Label != "需人工恢复" || card.RecoveryAction == "" || card.Href != "/magpie" {
			t.Fatalf("manual recovery card = %+v", card)
		}
		if page := pageHTML(t, srv, session); !strings.Contains(page, "需人工恢复") {
			t.Fatal("Magpie page missing manual recovery state")
		}
	})
}

func TestMagpieStartupRenderSerializesWithModeChangeUnderWriteLock(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		started <- struct{}{}
		<-release
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	key := "sk-synthetic-startup-serialize-key"
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	session, csrf := newBAPISession(t, srv)
	writeStarted := make(chan struct{}, 1)
	srv.runtime.beforeWriteLock = func() {
		select {
		case writeStarted <- struct{}{}:
		default:
		}
	}
	renderDone := make(chan struct{})
	go func() {
		srv.runtime.startupMagpieRender()
		close(renderDone)
	}()
	<-started
	// The inherited startup URL is a plain HTTP test endpoint while the saved
	// takeover target is HTTPS, so obtain the address-change confirmation
	// before holding the save request at the renderer serialization lock.
	previewCode, previewPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{
		"target": g.target,
	})
	if previewCode != http.StatusOK || previewPayload["address_changed"] != true {
		t.Fatalf("preview code=%d payload=%v", previewCode, previewPayload)
	}
	confirmToken, _ := previewPayload["confirm_token"].(string)
	if confirmToken == "" {
		t.Fatal("address change preview did not issue confirm token")
	}
	payload, err := json.Marshal(map[string]any{"target": g.target, "api_key": key, "confirm_token": confirmToken})
	if err != nil {
		t.Fatal(err)
	}
	saveDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:18443/api/magpie/connection/save", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://127.0.0.1:18443")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(session)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		saveDone <- rec
	}()
	select {
	case <-writeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("mode save never started")
	}
	held := false
	for i := 0; i < 100; i++ {
		select {
		case srv.runtime.opMu <- struct{}{}:
			<-srv.runtime.opMu
		default:
			held = true
		}
		if held {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !held {
		t.Fatal("mode save did not hold the single write lock while waiting for startup render")
	}
	select {
	case rec := <-saveDone:
		t.Fatalf("mode save completed during startup render: %d %s", rec.Code, rec.Body.String())
	default:
	}
	close(release)
	<-renderDone
	rec := <-saveDone
	if rec.Code != http.StatusOK {
		t.Fatalf("save status = %d body=%s", rec.Code, rec.Body.String())
	}
	select {
	case srv.runtime.opMu <- struct{}{}:
		<-srv.runtime.opMu
	default:
		t.Fatal("write lock was not released after mode transaction")
	}
	view := srv.runtime.magpiePageView()
	if view.Status.State != MagpieStateTakeover || view.Status.Label != "已接管" || view.StartupRender != nil {
		t.Fatalf("post-save view = %+v startup=%+v", view.Status, view.StartupRender)
	}
	raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
	var card OverviewMagpie
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	if card.State != MagpieStateTakeover || card.Label != "已接管" || card.StartupRender != nil {
		t.Fatalf("post-save overview card = %+v", card)
	}
	if _, exists, loadErr := LoadRuntimeModePending(RuntimeContractForHome(env.cfg.Home).Pending); loadErr != nil || exists {
		t.Fatalf("mode.pending left behind exists=%v err=%v", exists, loadErr)
	}
	if bytes.Contains(rec.Body.Bytes(), []byte(key)) {
		t.Fatal("save response leaked key")
	}
}

func TestMagpieStartupFailureIsNonBlockingAndOverviewRetryRecovers(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if fail.Load() {
			magpieWriteJSON(w, http.StatusInternalServerError, `{"error":"synthetic raw body should never leak"}`)
			return
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	key := "sk-synthetic-startup-retry-key-tail-246813579"
	srv, env := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	seedStartupClaudeFiles(t, env.cfg.Home)

	srv.runtime.startupMagpieRender()

	view := srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "failed" || view.StartupRender.Failure == nil {
		t.Fatalf("failed startup render view = %+v", view.StartupRender)
	}
	if strings.Contains(view.StartupRender.Failure.Reason, "raw body") || strings.Contains(view.StartupRender.Failure.Reason, "246813579") {
		t.Fatalf("failure leaked gateway body or key: %+v", view.StartupRender.Failure)
	}
	// Login and the admin APIs remain available while rendering failed.
	session, csrf := newBAPISession(t, srv)
	overviewPayload := apiJSONCallGet(t, srv, session, "/api/overview")
	raw, _ := json.Marshal(overviewPayload["magpie"])
	var card OverviewMagpie
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	if card.State != MagpieStateInherited || card.StartupRender == nil || card.StartupRender.Status != "failed" || card.StartupRender.Failure == nil {
		t.Fatalf("overview failed card = %+v", card)
	}
	overviewHTML := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
	for _, want := range []string{"data-overview-magpie-retry=\"startup\"", "重试", "启动自动配置失败"} {
		if !strings.Contains(overviewHTML, want) {
			t.Errorf("overview failure missing %q", want)
		}
	}
	page := pageHTML(t, srv, session)
	for _, want := range []string{`data-magpie-retry="startup"`, "重试", "启动自动配置失败"} {
		if !strings.Contains(page, want) {
			t.Errorf("Magpie failure missing %q", want)
		}
	}
	requestsBefore := len(rg.requestSnapshot())

	fail.Store(false)
	code, retryPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("retry code=%d payload=%v", code, retryPayload)
	}
	if retryPayload["ok"] != true {
		t.Fatalf("retry payload = %v", retryPayload)
	}
	cardHTML, _ := retryPayload["card_html"].(string)
	if !strings.Contains(cardHTML, "已按环境变量自动配置工具") || strings.Contains(cardHTML, "data-overview-magpie-retry") {
		t.Fatalf("retry card_html = %q", cardHTML)
	}
	if strings.Contains(cardHTML, "246813579") {
		t.Fatal("retry response leaked key tail")
	}
	if got := len(rg.requestSnapshot()); got != requestsBefore+1 {
		t.Fatalf("retry gateway requests = %d, want %d", got, requestsBefore+1)
	}
	codexConfig, err := os.ReadFile(filepath.Join(env.cfg.Home, ".codex", "config.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(codexConfig), rg.target) {
		t.Fatalf("retry did not render tools:\n%s", codexConfig)
	}
	view = srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "success" || view.StartupRender.Failure != nil {
		t.Fatalf("retry view = %+v", view.StartupRender)
	}
	// Retry requires session and CSRF.
	if code, _ := apiJSONCall(t, srv, session, "wrong-csrf", http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{}); code != http.StatusForbidden {
		t.Fatalf("retry wrong csrf code = %d", code)
	}
	if code, _ := apiJSONCall(t, srv, nil, "", http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{}); code != http.StatusUnauthorized {
		t.Fatalf("retry unauthenticated code = %d", code)
	}
}

func TestMagpieRetryRefusesNonInheritedModes(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	if code != http.StatusConflict {
		t.Fatalf("unconfigured retry code=%d payload=%v", code, payload)
	}
	if msg, _ := payload["error"].(string); !strings.Contains(msg, "继承配置") {
		t.Fatalf("unconfigured retry error = %q", msg)
	}
}

func TestMagpieConfirmCancelHasMagpieRoute(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("clear confirm code=%d payload=%v", code, payload)
	}
	token, _ := payload["confirm_token"].(string)
	code, cancelled := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/confirm/cancel", map[string]any{"confirm_token": token})
	if code != http.StatusOK || cancelled["cancelled"] != true {
		t.Fatalf("magpie cancel code=%d payload=%v", code, cancelled)
	}
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
	if code != http.StatusForbidden {
		t.Fatalf("cancelled token reuse code=%d", code)
	}
}

func TestRuntimeGateMagpieModeReasonsToStderr(t *testing.T) {
	cases := []struct {
		name     string
		prepare  func(t *testing.T, markerPath string)
		wantText string
	}{
		{
			name: "takeover",
			prepare: func(t *testing.T, markerPath string) {
				if _, err := WriteTakeoverMarkerForService(markerPath, TakeoverMarker{}, false, "main", ServiceMagpie, RuntimeModeTakeover); err != nil {
					t.Fatal(err)
				}
			},
			wantText: "已由 Web 接管",
		},
		{
			name: "disabled",
			prepare: func(t *testing.T, markerPath string) {
				if _, err := WriteTakeoverMarkerForService(markerPath, TakeoverMarker{}, false, "main", ServiceMagpie, RuntimeModeDisabled); err != nil {
					t.Fatal(err)
				}
			},
			wantText: "停用",
		},
		{
			name: "corrupt marker",
			prepare: func(t *testing.T, markerPath string) {
				if err := os.MkdirAll(filepath.Dir(markerPath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(markerPath, []byte("{broken"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantText: "运行标记损坏",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			paths := RuntimeContractForHome(home)
			tc.prepare(t, paths.Marker)
			renderLog := filepath.Join(home, "render.log")
			render := filepath.Join(home, "render.sh")
			script := fmt.Sprintf("#!/bin/sh\necho rendered >> %q\n", renderLog)
			if err := os.WriteFile(render, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := RunRuntimeGate(RuntimeGateOptions{
				Home: home, Service: ServiceMagpie, Profile: "main", RenderOnly: true,
				RenderCommand: render, Stdout: &stdout, Stderr: &stderr,
			})
			if code != 0 {
				t.Fatalf("gate code=%d stderr=%s", code, stderr.String())
			}
			if _, err := os.Stat(renderLog); !os.IsNotExist(err) {
				t.Fatal("render ran despite Magpie mode decision")
			}
			if !strings.Contains(stderr.String(), tc.wantText) || !strings.Contains(stderr.String(), "跳过 Magpie 渲染") {
				t.Fatalf("gate stderr missing reason %q: %s", tc.wantText, stderr.String())
			}
		})
	}
}
