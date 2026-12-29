package web

import (
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSyncTimeSurfacesUseServerFormattedFields(t *testing.T) {
	containerNow := time.Date(2026, 12, 24, 9, 15, 0, 0, time.FixedZone("UTC+8", 8*60*60))
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startSyncTestEnv(t, g, func(env *testEnv) {
		env.cfg.Now = func() time.Time { return containerNow }
	})
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)

	view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if view.Source.QueryAtText != "12-24 09:15" || view.Source.QueryAtDatetime != "2026-12-24T09:15:00+08:00" || !strings.Contains(view.Source.QueryAtTitle, "2026-12-24 09:15:00") {
		t.Fatalf("source query formatted time = %+v", view.Source)
	}
	if view.Source.ModelsAtText != "12-24 09:15" || view.Source.ModelsAtDatetime != "2026-12-24T09:15:00+08:00" || !strings.Contains(view.Source.ModelsAtTitle, "2026-12-24 09:15:00") {
		t.Fatalf("source models formatted time = %+v", view.Source)
	}
	page := syncPageHTML(t, srv, session, "/harness/sync")
	for _, want := range []string{
		`可调用 · <time title="2026-12-24 09:15:00 UTC&#43;8" datetime="2026-12-24T09:15:00&#43;08:00">12-24 09:15</time> 查询`,
		`1 个模型 · <time title="2026-12-24 09:15:00 UTC&#43;8" datetime="2026-12-24T09:15:00&#43;08:00">12-24 09:15</time> 更新`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("server rendered source time missing %q", want)
		}
	}

	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
		"confirm_token": decodeSyncPreview(t, payload).ConfirmToken,
	})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	result, _ := op["result"].(map[string]any)
	if result == nil || result["at_text"] != "12-24 09:15" || result["at_datetime"] != "2026-12-24T09:15:00+08:00" || !strings.Contains(result["at_title"].(string), "2026-12-24 09:15:00") {
		t.Fatalf("operation result formatted time = %v", op)
	}

	view = decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if view.LastSync == nil || view.LastSync.AtText != "12-24 09:15" || view.LastSync.AtDatetime != "2026-12-24T09:15:00+08:00" || !strings.Contains(view.LastSync.AtTitle, "2026-12-24 09:15:00") {
		t.Fatalf("last sync formatted time = %+v", view.LastSync)
	}
	resultPage := syncPageHTML(t, srv, session, "/harness/sync?result=1")
	for _, want := range []string{
		`上次同步 <time title="2026-12-24 09:15:00 UTC&#43;8" datetime="2026-12-24T09:15:00&#43;08:00">12-24 09:15</time>`,
		`data-result-pending="false"`,
	} {
		if !strings.Contains(resultPage, want) {
			t.Errorf("server rendered result time missing %q", want)
		}
	}
	if strings.Contains(resultPage, "2026-12-24T01:15:00Z") || strings.Contains(resultPage, "2026-12-24 09:15 UTC+8") {
		t.Error("result page exposed raw timestamp instead of MM-DD HH:MM display")
	}
}

func TestSyncPageViewResumesRunningOperation(t *testing.T) {
	srv, _ := startSyncTestEnv(t, newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody)), nil)
	session, _ := newBAPISession(t, srv)
	op, err := srv.runtime.ops.createSyncOperation(session.Value, []string{"dsh", "codex"})
	if err != nil {
		t.Fatalf("create running sync operation: %v", err)
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if view.Operation == nil || view.Operation.ID != op.ID || view.Operation.Status != "running" || !view.Pending {
		t.Fatalf("sync API view operation = %+v pending=%v", view.Operation, view.Pending)
	}
	page := syncPageHTML(t, srv, session, "/harness/sync")
	for _, want := range []string{
		`id="sync-page"`,
		`data-operation-id="` + op.ID + `"`,
		`data-operation-running="true"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("running operation page missing %q", want)
		}
	}

	finished := encodeSyncPresentationForTest(t, srv, session, op.ID)
	if !strings.Contains(finished, `data-operation-running="false"`) {
		t.Errorf("finished operation page missing running=false: %s", finished)
	}
}

func encodeSyncPresentationForTest(t *testing.T, srv *Server, session *http.Cookie, opID string) string {
	t.Helper()
	srv.runtime.ops.updateOperation(opID, func(op *Operation) {
		op.Status = "done"
	})
	return syncPageHTML(t, srv, session, "/harness/sync")
}

func TestMagpieGoSyncRequiresValidInheritedAddress(t *testing.T) {
	t.Run("invalid address hides go-sync entries and unlinks Claude hint", func(t *testing.T) {
		key := "sk-synthetic-invalid-address-key"
		srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
			env.cfg.AllowedTargets = nil
			env.cfg.Env = func(name string) string {
				switch name {
				case "MAGPIE_BASE_URL":
					return "https://127.0.0.1:18443"
				case "MAGPIE_API_KEY":
					return key
				}
				return ""
			}
		})
		session, _ := newBAPISession(t, srv)
		magpieView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if magpieView.Status.State != MagpieStateInherited || magpieView.GoSync {
			t.Fatalf("invalid inherited Magpie view go_sync=%v status=%+v", magpieView.GoSync, magpieView.Status)
		}
		if !magpieView.ClaudeStartupSkipped || magpieView.ClaudeStartupText != MagpieClaudeStartupAddressInvalidText {
			t.Fatalf("invalid inherited Claude hint = %+v", magpieView)
		}
		magpiePage := syncPageByPath(t, srv, session, "/magpie")
		if strings.Contains(magpiePage, `id="magpie-go-sync"`) {
			t.Error("invalid inherited Magpie page rendered 去同步")
		}
		for _, want := range []string{
			MagpieClaudeStartupAddressInvalidText + "</div>",
		} {
			if !strings.Contains(magpiePage, want) {
				t.Errorf("invalid inherited Magpie page missing %q", want)
			}
		}
		if strings.Contains(magpiePage, MagpieClaudeStartupSkipPrefix) || strings.Contains(magpiePage, MagpieClaudeStartupSkipSuffix) {
			t.Error("invalid inherited Magpie page kept linked Claude hint")
		}
		overviewPage := syncPageByPath(t, srv, session, "/")
		if strings.Contains(overviewPage, `id="overview-go-sync"`) {
			t.Error("invalid inherited overview rendered 去同步")
		}
		syncView := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if syncView.Entry.GoSync || syncView.Entry.AddressValid || syncView.Entry.Failure == nil || syncView.Entry.Failure.Class != "地址不可用" {
			t.Fatalf("invalid inherited sync entry = %+v", syncView.Entry)
		}
		if strings.Contains(magpiePage+overviewPage, key) {
			t.Error("invalid inherited pages leaked key")
		}
	})

	t.Run("valid address shows go-sync entries and linked Claude hint", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, _ := newBAPISession(t, srv)
		magpieView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if magpieView.Status.State != MagpieStateInherited || !magpieView.GoSync || !magpieView.ClaudeStartupSkipped || magpieView.ClaudeStartupText != MagpieClaudeStartupSkipText {
			t.Fatalf("valid inherited Magpie view = %+v", magpieView)
		}
		magpiePage := syncPageByPath(t, srv, session, "/magpie")
		for _, want := range []string{
			`id="magpie-go-sync" href="/harness/sync"`,
			MagpieClaudeStartupSkipPrefix + `<a href="/harness/sync">配置同步</a>` + MagpieClaudeStartupSkipSuffix,
		} {
			if !strings.Contains(magpiePage, want) {
				t.Errorf("valid inherited Magpie page missing %q", want)
			}
		}
		overviewPage := syncPageByPath(t, srv, session, "/")
		if !strings.Contains(overviewPage, `id="overview-go-sync" href="/harness/sync"`) {
			t.Error("valid inherited overview missing 去同步")
		}
		syncView := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
		if !syncView.Entry.GoSync || !syncView.Entry.AddressValid {
			t.Fatalf("valid inherited sync entry = %+v", syncView.Entry)
		}
		overview := apiJSONCallGet(t, srv, session, "/api/overview")
		rawMagpie, _ := overview["magpie"].(map[string]any)
		if rawMagpie == nil || rawMagpie["go_sync"] != true {
			t.Fatalf("valid overview magpie go_sync = %v", overview["magpie"])
		}
	})
}

func TestMagpieGoSyncAddressValidAvoidsSynchronousDNS(t *testing.T) {
	const domain = "https://public.example"
	const key = "sk-synthetic-local-policy-key"

	t.Run("takeover domain target renders entries without DNS", func(t *testing.T) {
		var dnsCalls atomic.Int64
		srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
			env.cfg.AllowedTargets = []string{domain}
			env.cfg.ResolveHostIP = func(string) ([]string, error) {
				dnsCalls.Add(1)
				return []string{"10.0.0.8"}, nil
			}
		})
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": domain, "api_key": key,
		})
		if code != http.StatusOK {
			t.Fatalf("save code=%d payload=%v", code, payload)
		}
		srv.runtime.cfg.AllowedTargets = nil
		dnsCalls.Store(0)

		magpieView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if magpieView.Status.State != MagpieStateTakeover || !magpieView.GoSync {
			t.Fatalf("takeover view state=%s go_sync=%v", magpieView.Status.State, magpieView.GoSync)
		}
		magpiePage := syncPageByPath(t, srv, session, "/magpie")
		overviewPage := syncPageByPath(t, srv, session, "/")
		if !strings.Contains(magpiePage, `id="magpie-go-sync"`) {
			t.Error("takeover Magpie page missing go-sync entry")
		}
		if !strings.Contains(overviewPage, `id="overview-go-sync"`) {
			t.Error("takeover overview missing go-sync entry")
		}
		overview := apiJSONCallGet(t, srv, session, "/api/overview")
		if rawMagpie, _ := overview["magpie"].(map[string]any); rawMagpie == nil || rawMagpie["go_sync"] != true {
			t.Fatalf("takeover overview magpie go_sync = %v", overview["magpie"])
		}
		if calls := dnsCalls.Load(); calls != 0 {
			t.Fatalf("takeover page rendering called ResolveHostIP %d times, want 0", calls)
		}
	})

	t.Run("inherited domain target renders entries without DNS", func(t *testing.T) {
		var dnsCalls atomic.Int64
		srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
			env.cfg.AllowedTargets = nil
			env.cfg.Env = func(name string) string {
				switch name {
				case "MAGPIE_BASE_URL":
					return domain
				case "MAGPIE_API_KEY":
					return key
				}
				return ""
			}
			env.cfg.Environ = func() []string {
				return []string{"PATH=/usr/bin:/bin", "MAGPIE_BASE_URL=" + domain, "MAGPIE_API_KEY=" + key}
			}
			env.cfg.ResolveHostIP = func(string) ([]string, error) {
				dnsCalls.Add(1)
				return []string{"10.0.0.8"}, nil
			}
		})
		session, _ := newBAPISession(t, srv)
		magpieView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if magpieView.Status.State != MagpieStateInherited || !magpieView.GoSync {
			t.Fatalf("inherited view state=%s go_sync=%v", magpieView.Status.State, magpieView.GoSync)
		}
		magpiePage := syncPageByPath(t, srv, session, "/magpie")
		overviewPage := syncPageByPath(t, srv, session, "/")
		if !strings.Contains(magpiePage, `id="magpie-go-sync"`) {
			t.Error("inherited Magpie page missing go-sync entry")
		}
		if !strings.Contains(overviewPage, `id="overview-go-sync"`) {
			t.Error("inherited overview missing go-sync entry")
		}
		if calls := dnsCalls.Load(); calls != 0 {
			t.Fatalf("inherited page rendering called ResolveHostIP %d times, want 0", calls)
		}
	})

	t.Run("loopback targets still rejected without DNS", func(t *testing.T) {
		for _, target := range []string{"https://127.0.0.1:18443", "https://localhost:18443", "https://[::1]:18443"} {
			t.Run(target, func(t *testing.T) {
				var dnsCalls atomic.Int64
				srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
					env.cfg.AllowedTargets = nil
					env.cfg.Env = func(name string) string {
						switch name {
						case "MAGPIE_BASE_URL":
							return target
						case "MAGPIE_API_KEY":
							return key
						}
						return ""
					}
					env.cfg.Environ = func() []string {
						return []string{"PATH=/usr/bin:/bin", "MAGPIE_BASE_URL=" + target, "MAGPIE_API_KEY=" + key}
					}
					env.cfg.ResolveHostIP = func(string) ([]string, error) {
						dnsCalls.Add(1)
						return []string{"93.184.216.34"}, nil
					}
				})
				session, _ := newBAPISession(t, srv)
				if magpieView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie")); magpieView.GoSync {
					t.Fatalf("loopback %s offered go-sync in API view", target)
				}
				if strings.Contains(syncPageByPath(t, srv, session, "/magpie"), `id="magpie-go-sync"`) {
					t.Errorf("loopback %s Magpie page offered go-sync", target)
				}
				if strings.Contains(syncPageByPath(t, srv, session, "/"), `id="overview-go-sync"`) {
					t.Errorf("loopback %s overview offered go-sync", target)
				}
				if calls := dnsCalls.Load(); calls != 0 {
					t.Fatalf("loopback %s page rendering called ResolveHostIP %d times", target, calls)
				}
			})
		}
	})

	t.Run("takeover private literals use local policy only", func(t *testing.T) {
		controller := &RuntimeController{cfg: Config{AllowedTargets: []string{"https://10.0.0.5:8443"}}}
		snapshot := func(raw string) State {
			target, err := ParseCredentialTarget(raw)
			if err != nil {
				t.Fatalf("ParseCredentialTarget(%q): %v", raw, err)
			}
			return State{Connections: ConnectionsState{Magpie: ServiceConnectionState{
				Mode:  ConnectionModeTakeover,
				Saved: &ConnectionRecord{Target: target},
			}}}
		}
		if !controller.magpieGoSyncAddressValid(snapshot("https://10.0.0.5:8443"), ConnectionModeTakeover) {
			t.Error("allowlisted private literal takeover should be valid")
		}
		if !controller.magpieGoSyncAddressValid(snapshot("https://public.example"), ConnectionModeTakeover) {
			t.Error("public domain takeover should be valid without DNS")
		}
		if controller.magpieGoSyncAddressValid(snapshot("https://10.0.0.9:8443"), ConnectionModeTakeover) {
			t.Error("unallowlisted private literal takeover should be invalid")
		}
		if controller.magpieGoSyncAddressValid(snapshot("https://box.internal:8443"), ConnectionModeTakeover) {
			t.Error("local suffix takeover should be invalid without DNS")
		}
		for _, raw := range []string{"https://127.0.0.1:8443", "https://localhost:8443", "https://[::1]:8443"} {
			if controller.magpieGoSyncAddressValid(snapshot(raw), ConnectionModeTakeover) {
				t.Errorf("loopback takeover %s should be invalid", raw)
			}
		}
		invalid := snapshot("https://public.example")
		invalid.Connections.Magpie.Saved.Target.Scheme = "http"
		if controller.magpieGoSyncAddressValid(invalid, ConnectionModeTakeover) {
			t.Error("non-canonical target should fail Validate")
		}
	})
}

func TestSyncPreviewAndApplyUseLocalTargetPolicyWithoutDNS(t *testing.T) {
	const key = "sk-synthetic-sync-local-policy-key"
	cases := []struct {
		name    string
		resolve func() ([]string, error)
	}{
		{name: "private resolution", resolve: func() ([]string, error) {
			return []string{"10.0.0.8"}, nil
		}},
		{name: "resolution error", resolve: func() ([]string, error) {
			return nil, errors.New("synthetic dns failure")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
			var localOnly atomic.Bool
			var dnsCalls atomic.Int64
			srv, _ := startSyncTestEnv(t, g, func(env *testEnv) {
				env.cfg.ResolveHostIP = func(string) ([]string, error) {
					if !localOnly.Load() {
						return []string{"203.0.113.10"}, nil
					}
					dnsCalls.Add(1)
					return tc.resolve()
				}
			})
			session, csrf := newBAPISession(t, srv)
			code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
				"target": g.target, "api_key": key,
			})
			if code != http.StatusOK {
				t.Fatalf("save code=%d payload=%v", code, payload)
			}
			syncQueryAndRefresh(t, srv, session, csrf)
			srv.runtime.cfg.AllowedTargets = nil
			localOnly.Store(true)
			dnsCalls.Store(0)

			view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
			if !view.Entry.Ready || !view.Entry.AddressValid || !view.Source.AddressValid || view.Entry.Failure != nil {
				t.Fatalf("sync page entry = %+v source=%+v", view.Entry, view.Source)
			}
			page := syncPageByPath(t, srv, session, "/harness/sync")
			if !strings.Contains(page, `data-entry-kind="form"`) || strings.Contains(page, `data-entry-kind="address_invalid"`) {
				t.Fatalf("sync page did not render the form for a locally valid takeover domain")
			}
			if calls := dnsCalls.Load(); calls != 0 {
				t.Fatalf("sync page rendering called ResolveHostIP %d times, want 0", calls)
			}

			code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"mcp"}, "", ""))
			if calls := dnsCalls.Load(); calls != 0 {
				t.Fatalf("sync preview called ResolveHostIP %d times, want 0", calls)
			}
			if code != http.StatusOK {
				t.Fatalf("preview code=%d payload=%v", code, payload)
			}
			preview := decodeSyncPreview(t, payload)
			if preview.ConfirmToken == "" {
				t.Fatal("preview returned no confirm token")
			}

			code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
				"confirm_token": preview.ConfirmToken,
			})
			if calls := dnsCalls.Load(); calls != 0 {
				t.Fatalf("sync apply called ResolveHostIP %d times, want 0", calls)
			}
			if code != http.StatusOK {
				t.Fatalf("apply code=%d payload=%v", code, payload)
			}
			waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
			if calls := dnsCalls.Load(); calls != 0 {
				t.Fatalf("sync apply operation called ResolveHostIP %d times, want 0", calls)
			}
		})
	}
}
