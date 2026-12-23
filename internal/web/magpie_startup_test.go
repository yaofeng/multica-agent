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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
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
		"使用环境配置", `<a href="/sync">工具同步</a>`,
		"已按环境变量自动配置工具",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("Magpie page missing %q", want)
		}
	}
	inlineNote := MagpieClaudeStartupSkipPrefix + `<a href="/sync">工具同步</a>` + MagpieClaudeStartupSkipSuffix
	if !strings.Contains(page, inlineNote) {
		t.Fatalf("Magpie page did not render only 工具同步 as an inline link: %s", page)
	}
	if strings.Contains(page, MagpieClaudeStartupSkipText) {
		t.Fatal("Magpie page raw HTML embedded the full skip sentence separately from its inline link")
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
	if view.StartupRender.Failure.Class != "地址无效" {
		t.Fatalf("invalid address failure class = %q", view.StartupRender.Failure.Class)
	}
	reason := view.StartupRender.Failure.Reason
	if !strings.HasPrefix(reason, "MAGPIE 地址无效，未修改工具配置。\n详情：") ||
		!strings.Contains(reason, "invalid MAGPIE_BASE_URL") || !strings.Contains(reason, "URL scheme must be http or https") {
		t.Fatalf("invalid address failure was not classified with raw details on second line: %q", reason)
	}
	if view.StartupRender.Failure.NextStep == "" {
		t.Fatal("invalid address failure missing next step")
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
	for _, want := range []string{"地址无效", "详情：", "invalid MAGPIE_BASE_URL", "重试"} {
		if !strings.Contains(page, want) {
			t.Errorf("Magpie page invalid address failure missing %q", want)
		}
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
		overview := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
		if strings.Contains(overview, `data-overview-magpie-startup-panel`) || strings.Contains(overview, `data-overview-magpie-retry="startup"`) {
			t.Fatalf("overview corrupt marker recovery rendered startup panel or retry: %s", overview)
		}
		if card.RecoveryAction == "" || !strings.Contains(overview, card.RecoveryAction) {
			t.Fatalf("overview corrupt marker recovery missing recovery action %q", card.RecoveryAction)
		}
	})

	t.Run("marker state mismatch blocks startup without render", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
		})
		paths := RuntimeContractForHome(env.cfg.Home)
		if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMagpie, RuntimeModeTakeover); err != nil {
			t.Fatal(err)
		}
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("marker/state mismatch startup contacted gateway")
		}
		assertNoToolWrites(t, env.cfg.Home)
		view := srv.runtime.magpiePageView()
		if view.StartupRender == nil || view.StartupRender.Status != "failed" || view.StartupRender.Failure == nil {
			t.Fatalf("marker/state mismatch startup view = %+v", view.StartupRender)
		}
		if view.StartupRender.Failure.Class != "需人工恢复" || !strings.Contains(view.StartupRender.Failure.Reason, "运行标记与状态不一致") || view.StartupRender.Failure.NextStep == "" {
			t.Fatalf("marker/state mismatch failure = %+v", view.StartupRender.Failure)
		}
		session, _ := newBAPISession(t, srv)
		page := pageHTML(t, srv, session)
		for _, want := range []string{"运行标记与状态不一致", "需人工恢复", view.Status.RecoveryAction} {
			if !strings.Contains(page, want) {
				t.Errorf("magpie page mismatch recovery missing %q", want)
			}
		}
		for _, unwanted := range []string{`data-magpie-startup="failed"`, `data-magpie-retry="startup"`, "下一步：", "重试", "启动时的自动配置没有写入 Claude 的密钥"} {
			if strings.Contains(page, unwanted) {
				t.Errorf("magpie page mismatch recovery repeated startup details %q", unwanted)
			}
		}
		raw, _ := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview")["magpie"])
		var card OverviewMagpie
		_ = json.Unmarshal(raw, &card)
		if card.StartupRender == nil || card.StartupRender.Status != "failed" || card.StartupRender.Failure == nil || card.StartupRender.Failure.Class != "需人工恢复" {
			t.Fatalf("marker/state mismatch overview card = %+v", card)
		}
		overview := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
		if strings.Contains(overview, `data-overview-magpie-startup-panel`) || strings.Contains(overview, `data-overview-magpie-retry="startup"`) {
			t.Fatalf("overview mismatch recovery rendered startup panel or retry: %s", overview)
		}
		if card.RecoveryAction == "" || !strings.Contains(overview, card.RecoveryAction) {
			t.Fatalf("overview mismatch recovery missing recovery action %q", card.RecoveryAction)
		}
	})

	t.Run("runtime lock busy blocks startup without render", func(t *testing.T) {
		var holder *RuntimeLock
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
			lock, err := AcquireRuntimeLock(env.cfg.Home)
			if err != nil {
				t.Fatal(err)
			}
			holder = lock
		})
		t.Cleanup(func() {
			if holder != nil {
				holder.Release()
			}
		})
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("lock busy startup contacted gateway")
		}
		assertNoToolWrites(t, env.cfg.Home)
		view := srv.runtime.magpiePageView()
		if !view.Status.LockHeld {
			t.Fatalf("lock busy page status = %+v", view.Status)
		}
		if view.StartupRender == nil || view.StartupRender.Status != "failed" || view.StartupRender.Failure == nil {
			t.Fatalf("lock busy startup view = %+v", view.StartupRender)
		}
		if view.StartupRender.Failure.Class != "运行锁占用" || !strings.Contains(view.StartupRender.Failure.Reason, "另一个入口持有运行锁") || view.StartupRender.Failure.NextStep != "请等待另一个入口结束后重启服务。" {
			t.Fatalf("lock busy failure = %+v", view.StartupRender.Failure)
		}
		if view.Status.LockMessage != "另一个入口持有运行锁；当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。" {
			t.Fatalf("lock busy lock message = %q", view.Status.LockMessage)
		}
		session, _ := newBAPISession(t, srv)
		page := pageHTML(t, srv, session)
		for _, want := range []string{
			"另一个入口持有运行锁",
			"<strong>另一个入口持有运行锁</strong><span>当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。</span>",
		} {
			if !strings.Contains(page, want) {
				t.Errorf("magpie page lock busy missing %q", want)
			}
		}
		for _, unwanted := range []string{"运行锁占用", "下一步：", "重试", `data-magpie-startup="failed"`, `data-magpie-retry="startup"`, "启动时的自动配置没有写入 Claude 的密钥"} {
			if strings.Contains(page, unwanted) {
				t.Errorf("magpie page lock busy repeated startup details %q", unwanted)
			}
		}
		overview := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
		if strings.Contains(overview, `data-overview-magpie-retry="startup"`) {
			t.Error("overview lock busy startup result still rendered retry button")
		}
		if !strings.Contains(overview, `data-overview-magpie-startup-panel="failed"`) {
			t.Error("overview lock busy startup result no longer shows the lock explanation panel")
		}
	})

	t.Run("state store read-only blocks startup without render", func(t *testing.T) {
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
			if err := os.WriteFile(env.cfg.StateFile, []byte("{not-json"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		before := len(g.requestSnapshot())
		srv.runtime.startupMagpieRender()
		if len(g.requestSnapshot()) != before {
			t.Fatal("state read-only startup contacted gateway")
		}
		assertNoToolWrites(t, env.cfg.Home)
		view := srv.runtime.magpiePageView()
		if view.StartupRender == nil || view.StartupRender.Status != "failed" || view.StartupRender.Failure == nil {
			t.Fatalf("state read-only startup view = %+v", view.StartupRender)
		}
		if view.StartupRender.Failure.Class != "状态存储只读" || !strings.Contains(view.StartupRender.Failure.Reason, "状态存储只读") || view.StartupRender.Failure.NextStep == "" {
			t.Fatalf("state read-only failure = %+v", view.StartupRender.Failure)
		}
		session, _ := newBAPISession(t, srv)
		page := pageHTML(t, srv, session)
		for _, want := range []string{"状态存储只读", "需人工恢复", view.Status.RecoveryAction} {
			if !strings.Contains(page, want) {
				t.Errorf("magpie page state read-only missing %q", want)
			}
		}
		for _, unwanted := range []string{"下一步：", "重试", `data-magpie-startup="failed"`, `data-magpie-retry="startup"`} {
			if strings.Contains(page, unwanted) {
				t.Errorf("magpie page state read-only repeated startup details %q", unwanted)
			}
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
	if view.StartupRender == nil || view.StartupRender.Status != "partial" || view.StartupRender.Failure == nil {
		t.Fatalf("partial startup render view = %+v", view.StartupRender)
	}
	if view.StartupRender.Failure.Class != "模型列表没有取到" {
		t.Fatalf("partial failure class = %q", view.StartupRender.Failure.Class)
	}
	wantSummary := "DSH、Codex 已配置；模型列表没有取到，可用模型清单没有更新。"
	if !strings.HasPrefix(view.StartupRender.Failure.Reason, wantSummary+"\n详情：") {
		t.Fatalf("partial reason = %q, want %q with details", view.StartupRender.Failure.Reason, wantSummary)
	}
	if view.StartupRender.Failure.NextStep != "工具已可使用。请检查 Magpie 网关的地址、密钥与模型列表接口后重试，重试不会重复写入。" {
		t.Fatalf("partial next step = %q", view.StartupRender.Failure.NextStep)
	}
	if strings.Contains(view.StartupRender.Failure.Reason, "raw body") || strings.Contains(view.StartupRender.Failure.Reason, "246813579") {
		t.Fatalf("partial failure leaked gateway body or key: %+v", view.StartupRender.Failure)
	}
	// Login and the admin APIs remain available while rendering is partial.
	session, csrf := newBAPISession(t, srv)
	overviewPayload := apiJSONCallGet(t, srv, session, "/api/overview")
	raw, _ := json.Marshal(overviewPayload["magpie"])
	var card OverviewMagpie
	if err := json.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	if card.State != MagpieStateInherited || card.StartupRender == nil || card.StartupRender.Status != "partial" || card.StartupRender.Failure == nil {
		t.Fatalf("overview partial card = %+v", card)
	}
	overviewHTML := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
	for _, want := range []string{"data-overview-magpie-retry=\"startup\"", "重试", "部分完成", wantSummary, "详情："} {
		if !strings.Contains(overviewHTML, want) {
			t.Errorf("overview partial missing %q", want)
		}
	}
	page := pageHTML(t, srv, session)
	for _, want := range []string{`data-magpie-retry="startup"`, "重试", "部分完成", wantSummary, "详情：", `class="warn" role="status" data-magpie-startup="partial"`} {
		if !strings.Contains(page, want) {
			t.Errorf("Magpie partial missing %q", want)
		}
	}
	if !strings.Contains(overviewHTML, `class="warn" role="status" data-overview-magpie-startup-panel="partial"`) {
		t.Fatalf("overview partial missing warning class and status role")
	}
	for _, html := range []string{page, overviewHTML} {
		for _, forbidden := range []string{
			`class="error" role="alert" data-magpie-startup="partial"`,
			`class="error" data-magpie-startup="partial" role="alert"`,
			`class="error" role="alert" data-overview-magpie-startup-panel="partial"`,
		} {
			if strings.Contains(html, forbidden) {
				t.Fatalf("partial startup rendered with error styling: %q", forbidden)
			}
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

const magpieToolIncompleteNextStep = "已写入的工具可以使用。请按「详情」检查没有完成的工具的配置目录；模型列表也没有取到时，再检查 Magpie 网关的地址、密钥与模型列表接口。处理后重试，重试不会重复写入。"

func TestMagpieStartupToolFailureIsPartial(t *testing.T) {
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	key := "sk-synthetic-startup-partial-tool-key"
	srv, env := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
		if err := os.MkdirAll(filepath.Join(env.cfg.Home, ".codex", "config.toml"), 0o700); err != nil {
			t.Fatal(err)
		}
	})

	srv.runtime.startupMagpieRender()

	view := srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "partial" || view.StartupRender.Failure == nil {
		t.Fatalf("tool failure startup view = %+v", view.StartupRender)
	}
	if view.StartupRender.Failure.Class != "某个工具写入失败" {
		t.Fatalf("tool failure class = %q", view.StartupRender.Failure.Class)
	}
	wantSummary := "DSH 已配置；Codex 没有配置完成。"
	if !strings.HasPrefix(view.StartupRender.Failure.Reason, wantSummary+"\n详情：") {
		t.Fatalf("tool failure reason = %q", view.StartupRender.Failure.Reason)
	}
	if view.StartupRender.Failure.NextStep != magpieToolIncompleteNextStep {
		t.Fatalf("tool failure next step = %q", view.StartupRender.Failure.NextStep)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml")); err != nil {
		t.Fatalf("partial startup did not configure DSH: %v", err)
	}
	if info, err := os.Stat(filepath.Join(env.cfg.Home, ".codex", "config.toml")); err != nil || !info.IsDir() {
		t.Fatalf("Codex config path unexpectedly changed: info=%v err=%v", info, err)
	}
	session, _ := newBAPISession(t, srv)
	overviewHTML := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
	page := pageHTML(t, srv, session)
	for _, html := range []struct {
		name string
		body string
	}{{"overview", overviewHTML}, {"magpie", page}} {
		for _, want := range []string{"部分完成", wantSummary, "详情：", magpieToolIncompleteNextStep, "重试"} {
			if !strings.Contains(html.body, want) {
				t.Errorf("%s partial missing %q", html.name, want)
			}
		}
		if strings.Contains(html.body, key) {
			t.Errorf("%s partial leaked key", html.name)
		}
	}
}

func TestMagpieStartupWrittenIncompleteStaysPartialAcrossRetry(t *testing.T) {
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	fakeCodex := filepath.Join(t.TempDir(), "fake-codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\necho 'synthetic codex template unavailable' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	key := "sk-synthetic-startup-written-incomplete-key"
	srv, env := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		env.cfg.LookPath = func(name string) (string, error) {
			if name == "codex" {
				return fakeCodex, nil
			}
			return "/usr/local/bin/" + name, nil
		}
	})
	if err := os.Remove(filepath.Join(env.cfg.Home, ".codex", "models.json")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	srv.runtime.startupMagpieRender()

	view := srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "partial" || view.StartupRender.Failure == nil {
		t.Fatalf("written-incomplete startup view = %+v", view.StartupRender)
	}
	if view.StartupRender.Failure.Class == "某个工具写入失败" || view.StartupRender.Failure.Class != "某个工具配置不完整" {
		t.Fatalf("written-incomplete class = %q", view.StartupRender.Failure.Class)
	}
	wantSummary := "DSH 已配置；Codex 已写入配置，但有内容没有完成。"
	if !strings.HasPrefix(view.StartupRender.Failure.Reason, wantSummary+"\n详情：") {
		t.Fatalf("written-incomplete reason = %q", view.StartupRender.Failure.Reason)
	}
	if view.StartupRender.Failure.NextStep != magpieToolIncompleteNextStep {
		t.Fatalf("written-incomplete next step = %q", view.StartupRender.Failure.NextStep)
	}
	codexConfig := filepath.Join(env.cfg.Home, ".codex", "config.toml")
	beforeInfo, err := os.Stat(codexConfig)
	if err != nil {
		t.Fatalf("written-incomplete did not write Codex config: %v", err)
	}
	beforeBytes, err := os.ReadFile(codexConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(beforeBytes), rg.target) {
		t.Fatalf("Codex config missing target:\n%s", beforeBytes)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.Home, ".codex", "models.json")); !os.IsNotExist(err) {
		t.Fatalf("Codex catalog unexpectedly created: %v", err)
	}
	session, csrf := newBAPISession(t, srv)
	overviewHTML := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
	page := pageHTML(t, srv, session)
	for _, html := range []struct {
		name string
		body string
	}{{"overview", overviewHTML}, {"magpie", page}} {
		for _, want := range []string{"部分完成", wantSummary, "详情：", magpieToolIncompleteNextStep, "重试"} {
			if !strings.Contains(html.body, want) {
				t.Errorf("%s written-incomplete missing %q", html.name, want)
			}
		}
		if strings.Contains(html.body, "某个工具写入失败") {
			t.Errorf("%s written-incomplete still shows tool write failure", html.name)
		}
		if strings.Contains(html.body, key) {
			t.Errorf("%s written-incomplete leaked key", html.name)
		}
	}

	code, retryPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("written-incomplete retry code=%d payload=%v", code, retryPayload)
	}
	retryView := decodeMagpieView(t, map[string]any{"startup_render": retryPayload["startup_render"], "status": map[string]any{"state": "inherited"}})
	if retryView.StartupRender == nil || retryView.StartupRender.Status != "partial" || retryView.StartupRender.Failure == nil {
		t.Fatalf("written-incomplete retry view = %+v", retryView.StartupRender)
	}
	if retryView.StartupRender.Failure.Class != view.StartupRender.Failure.Class ||
		retryView.StartupRender.Failure.Reason != view.StartupRender.Failure.Reason ||
		retryView.StartupRender.Failure.NextStep != view.StartupRender.Failure.NextStep {
		t.Fatalf("retry failure changed:\nfirst  = %+v\nsecond = %+v", view.StartupRender.Failure, retryView.StartupRender.Failure)
	}
	cardHTML, _ := retryPayload["card_html"].(string)
	statusHTML, _ := retryPayload["status_html"].(string)
	for _, html := range []string{cardHTML, statusHTML} {
		if !strings.Contains(html, wantSummary) || !strings.Contains(html, magpieToolIncompleteNextStep) {
			t.Fatalf("retry HTML lost written-incomplete display: %q", html)
		}
		if strings.Contains(html, "某个工具写入失败") {
			t.Fatalf("retry HTML shows tool write failure: %q", html)
		}
	}
	afterInfo, err := os.Stat(codexConfig)
	if err != nil {
		t.Fatal(err)
	}
	afterBytes, err := os.ReadFile(codexConfig)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBytes) != string(beforeBytes) || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatal("retry rewrote an already-matching Codex config")
	}
}

func TestMagpieStartupPanicGuardReleasesLocksAndRetryRecovers(t *testing.T) {
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	key := "sk-synthetic-startup-panic-key"
	srv, env := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	srv.runtime.magpieRenderHook = func(render.Config) render.RunResult {
		panic("synthetic-startup-panic-stack-marker")
	}

	srv.runtime.startupMagpieRender()

	if got := len(rg.requestSnapshot()); got != 0 {
		t.Fatalf("panic path contacted gateway %d times", got)
	}
	view := srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "failed" || view.StartupRender.Failure == nil {
		t.Fatalf("panic startup view = %+v", view.StartupRender)
	}
	if view.StartupRender.Failure.Class != "内部错误" || view.StartupRender.Failure.Reason != "启动自动配置时发生内部错误。" || view.StartupRender.Failure.NextStep != "请查看服务日志后重试。" {
		t.Fatalf("panic failure = %+v", view.StartupRender.Failure)
	}
	stderr := env.stderr.String()
	if !strings.Contains(stderr, "[web] Magpie startup auto-render panic: synthetic-startup-panic-stack-marker") || !strings.Contains(stderr, "goroutine ") {
		t.Fatalf("panic stack missing from stderr: %s", stderr)
	}
	session, csrf := newBAPISession(t, srv)
	page := pageHTML(t, srv, session)
	overviewHTML := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
	for _, html := range []string{page, overviewHTML} {
		for _, forbidden := range []string{"synthetic-startup-panic-stack-marker", "goroutine ", "runtime/debug.Stack"} {
			if strings.Contains(html, forbidden) {
				t.Fatalf("panic stack leaked into HTML (%q): %s", forbidden, html)
			}
		}
	}
	if strings.Contains(page, "type while") || strings.Contains(page, "goroutine ") {
		t.Fatal("panic stack leaked into page")
	}
	// A successful retry proves the management service stayed alive and the
	// render lock (and write lock) were released after the panic.
	srv.runtime.magpieRenderHook = nil
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("retry after panic code=%d payload=%v", code, payload)
	}
	rawPayload, _ := json.Marshal(payload)
	if strings.Contains(string(rawPayload), "synthetic-startup-panic-stack-marker") || strings.Contains(string(rawPayload), "goroutine ") {
		t.Fatal("panic stack leaked into retry payload")
	}
	view = srv.runtime.magpiePageView()
	if view.StartupRender == nil || view.StartupRender.Status != "success" || view.StartupRender.Failure != nil {
		t.Fatalf("post-panic retry view = %+v", view.StartupRender)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.Home, ".codex", "config.toml")); err != nil {
		t.Fatalf("retry after panic did not configure Codex: %v", err)
	}
}

func TestMagpieRestoreStartsStartupAutoConfigWithoutBlockingResponse(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	key := "sk-synthetic-restore-autostart-key"
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	session, csrf := newBAPISession(t, srv)
	previewCode, previewPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{
		"target": g.target,
	})
	if previewCode != http.StatusOK || previewPayload["address_changed"] != true {
		t.Fatalf("save preview code=%d payload=%v", previewCode, previewPayload)
	}
	saveToken, _ := previewPayload["confirm_token"].(string)
	if saveToken == "" {
		t.Fatal("save preview did not issue confirm token")
	}
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": key, "confirm_token": saveToken,
	})
	if code != http.StatusOK {
		t.Fatalf("save takeover code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore/confirm", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("restore confirm code=%d payload=%v", code, payload)
	}
	token, _ := payload["confirm_token"].(string)
	if token == "" {
		t.Fatal("restore confirm did not issue token")
	}
	type restoreResult struct {
		code    int
		payload map[string]any
	}
	restoreCh := make(chan restoreResult, 1)
	go func() {
		c, p := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore", map[string]any{"confirm_token": token})
		restoreCh <- restoreResult{code: c, payload: p}
	}()
	var restored restoreResult
	select {
	case restored = <-restoreCh:
	case <-time.After(3 * time.Second):
		t.Fatal("restore response blocked on startup auto-configuration")
	}
	if restored.code != http.StatusOK {
		t.Fatalf("restore code=%d payload=%v", restored.code, restored.payload)
	}
	view := decodeMagpieView(t, restored.payload)
	if view.Status.State != MagpieStateInherited || view.StartupRender == nil || view.StartupRender.Status != "running" {
		t.Fatalf("restore response view = status=%+v startup=%+v", view.Status, view.StartupRender)
	}
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("restore did not start startup auto-configuration")
	}
	statusPayload := apiJSONCallGet(t, srv, session, "/api/magpie/startup-render")
	if statusPayload["ok"] != true {
		t.Fatalf("startup status payload = %v", statusPayload)
	}
	statusHTML, _ := statusPayload["status_html"].(string)
	cardHTML, _ := statusPayload["card_html"].(string)
	if !strings.Contains(statusHTML, "配置中") || !strings.Contains(cardHTML, "配置中") {
		t.Fatalf("running status polling response missing 配置中: status=%q card=%q", statusHTML, cardHTML)
	}
	if strings.Contains(statusHTML, `data-magpie-retry="startup"`) || strings.Contains(cardHTML, `data-overview-magpie-retry="startup"`) {
		t.Fatalf("running status polling response should not offer retry: status=%q card=%q", statusHTML, cardHTML)
	}
	if rec := performRequest(srv, http.MethodGet, "/api/magpie/startup-render", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated startup status code = %d", rec.Code)
	}
	unblock()
	deadline := time.Now().Add(3 * time.Second)
	for {
		current := srv.runtime.storedMagpieStartupRender()
		if current != nil && current.Status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restore startup auto-config did not finish: %+v", current)
		}
		time.Sleep(10 * time.Millisecond)
	}
	finalPayload := apiJSONCallGet(t, srv, session, "/api/magpie/startup-render")
	finalView := decodeMagpieView(t, finalPayload)
	if finalView.StartupRender == nil || finalView.StartupRender.Status != "success" || finalView.StartupRender.Failure != nil {
		t.Fatalf("restore startup final view = %+v", finalView.StartupRender)
	}
	codexConfig, err := os.ReadFile(filepath.Join(env.cfg.Home, ".codex", "config.toml"))
	if err != nil {
		t.Fatalf("restore startup did not configure Codex: %v", err)
	}
	if !strings.Contains(string(codexConfig), rg.target) {
		t.Fatalf("restore startup Codex config did not use environment target:\n%s", codexConfig)
	}
}

func TestMagpieStartupPollingEndpointsDoNotQueryDaemonStatus(t *testing.T) {
	rg := newMagpieHTTPTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
	})
	key := "sk-synthetic-startup-poll-daemon-key"
	statusCalls := filepath.Join(t.TempDir(), "daemon-status-calls")
	script := filepath.Join(t.TempDir(), "fake-multica")
	quoted := "'" + strings.ReplaceAll(statusCalls, "'", `'\''`) + "'"
	writeFakeMultica(t, script, fmt.Sprintf(`if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then
  printf 'called\n' >> %s
  echo '{"status":"running"}'
  exit 0
fi
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then exec sleep 30; fi
exit 0`, quoted))
	srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(rg.target, key, "group/deepseek-v4.1-flash")
		env.cfg.MulticaCLI = script
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	if err := srv.runtime.daemon.Start(ConnectionModeInherited, CredentialTarget{}, "synthetic-fingerprint"); err != nil {
		t.Fatalf("start fake daemon: %v", err)
	}
	srv.runtime.startupMagpieRender()
	if view := srv.runtime.magpiePageView(); view.StartupRender == nil || view.StartupRender.Status != "success" {
		t.Fatalf("precondition startup render = %+v", view.StartupRender)
	}
	session, csrf := newBAPISession(t, srv)
	baselineCalls := 0
	if raw, err := os.ReadFile(statusCalls); err == nil {
		baselineCalls = len(strings.Fields(string(raw)))
	}

	statusPayload := apiJSONCallGet(t, srv, session, "/api/magpie/startup-render")
	if statusPayload["ok"] != true {
		t.Fatalf("status payload = %v", statusPayload)
	}
	if cardHTML, _ := statusPayload["card_html"].(string); !strings.Contains(cardHTML, "Magpie") {
		t.Fatalf("status card_html missing Magpie card: %q", cardHTML)
	}
	code, retryPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	if code != http.StatusOK || retryPayload["ok"] != true {
		t.Fatalf("retry code=%d payload=%v", code, retryPayload)
	}
	if cardHTML, _ := retryPayload["card_html"].(string); !strings.Contains(cardHTML, "Magpie") {
		t.Fatalf("retry card_html missing Magpie card: %q", cardHTML)
	}
	afterEndpoints := baselineCalls
	if raw, err := os.ReadFile(statusCalls); err == nil {
		afterEndpoints = len(strings.Fields(string(raw)))
	}
	if afterEndpoints != baselineCalls {
		t.Fatalf("magpie polling endpoints ran daemon status: %d -> %d calls", baselineCalls, afterEndpoints)
	}

	// Prove the fake CLI records a status probe when one is actually issued.
	_ = srv.runtime.daemon.StatusView()
	if raw, err := os.ReadFile(statusCalls); err == nil {
		if got := len(strings.Fields(string(raw))); got <= afterEndpoints {
			t.Fatalf("daemon status probe did not record calls: %d -> %d", afterEndpoints, got)
		}
	} else {
		t.Fatalf("daemon status probe did not record calls: %v", err)
	}
}

func TestMagpieRestorePanicReleasesWriteAndRenderLocks(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	srv.runtime.magpieRestoreHook = func() {
		panic("synthetic restore lock panic")
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		_, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore", map[string]any{"confirm_token": "unused"})
	}()
	srv.runtime.magpieRestoreHook = nil
	if !panicked {
		t.Fatal("restore hook did not panic")
	}
	if srv.runtime.writeOperationInProgress() {
		t.Fatal("restore panic kept the write lock held")
	}
	if !srv.runtime.magpieRenderMu.TryLock() {
		t.Fatal("restore panic kept magpieRenderMu held")
	}
	srv.runtime.magpieRenderMu.Unlock()
}

func TestMagpieStartupRetryBusyAndStalePendingConflict(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	key := "sk-synthetic-startup-retry-conflict-key"
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = startupEnvFor(g.target, key, "group/deepseek-v4.1-flash")
	})
	assertNoToolWrites := func(t *testing.T) {
		t.Helper()
		for _, rel := range []string{".codex/config.toml", ".dsh/cordis.patch.yml", ".claude/settings.json", ".claude.json"} {
			if _, err := os.Stat(filepath.Join(env.cfg.Home, rel)); !os.IsNotExist(err) {
				t.Errorf("conflict retry wrote %s (err=%v)", rel, err)
			}
		}
	}
	session, csrf := newBAPISession(t, srv)

	srv.runtime.opMu <- struct{}{}
	before := len(g.requestSnapshot())
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	<-srv.runtime.opMu
	if code != http.StatusConflict {
		t.Fatalf("busy retry code=%d payload=%v", code, payload)
	}
	if msg, _ := payload["error"].(string); msg != "另一个操作正在进行，请稍后重试。" || strings.Contains(msg, "需人工恢复") {
		t.Fatalf("busy retry error = %q", msg)
	}
	if len(g.requestSnapshot()) != before {
		t.Fatal("busy retry contacted gateway")
	}
	assertNoToolWrites(t)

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
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/startup-render/retry", map[string]any{})
	if code != http.StatusConflict {
		t.Fatalf("stale pending retry code=%d payload=%v", code, payload)
	}
	msg, _ := payload["error"].(string)
	if strings.Contains(msg, "另一个操作正在进行") || !strings.Contains(msg, "需人工恢复") || !strings.Contains(msg, "Magpie 模式切换尚未完成") {
		t.Fatalf("stale pending retry error = %q", msg)
	}
	if len(g.requestSnapshot()) != before {
		t.Fatal("stale pending retry contacted gateway")
	}
	assertNoToolWrites(t)
	if err := os.Remove(paths.Pending); err != nil {
		t.Fatal(err)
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

func TestMagpieRenderOutcomeSkippedProfileWithNoWritesIsNotWrittenIncomplete(t *testing.T) {
	const skipped = "跳过 DSH profile: symlink"
	cases := []struct {
		name     string
		steps    []render.StepResult
		want     string
		wantText string
	}{
		{
			name:     "only skipped step fails",
			steps:    []render.StepResult{{Name: "dsh", Error: skipped}},
			want:     "failed",
			wantText: "DSH 没有配置完成。",
		},
		{
			name:     "skipped step beside configured tool",
			steps:    []render.StepResult{{Name: "dsh", Error: skipped}, {Name: "Codex", Success: true}},
			want:     "partial",
			wantText: "Codex 已配置；DSH 没有配置完成。",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, failure, _ := magpieRenderOutcome(render.RunResult{
				Ran:           true,
				ModelsFetched: true,
				Steps:         tc.steps,
				Warnings:      []string{skipped},
			})
			if status != tc.want {
				t.Fatalf("status = %q, want %q", status, tc.want)
			}
			if !strings.HasPrefix(failure.Reason, tc.wantText) {
				t.Fatalf("reason = %q, want prefix %q", failure.Reason, tc.wantText)
			}
			if strings.Contains(failure.Reason, "已写入配置") {
				t.Fatalf("reason claimed written configuration with no writes: %q", failure.Reason)
			}
		})
	}
}
