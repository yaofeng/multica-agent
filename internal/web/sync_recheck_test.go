package web

import (
	"net/http"
	"testing"
)

func TestSyncRecheckClearsUnverifiedBindingWhenFilesUnchanged(t *testing.T) {
	scenarios := []struct {
		name  string
		setup func(t *testing.T) (*Server, *testEnv, *http.Cookie, string)
	}{
		{
			name: "takeover",
			setup: func(t *testing.T) (*Server, *testEnv, *http.Cookie, string) {
				g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
				setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
				return setup.srv, setup.env, setup.session, setup.csrf
			},
		},
		{
			name: "inherited",
			setup: func(t *testing.T) (*Server, *testEnv, *http.Cookie, string) {
				g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
				srv, env := startSyncTestEnv(t, g, nil)
				session, csrf := newBAPISession(t, srv)
				syncQueryAndRefresh(t, srv, session, csrf)
				applySyncOperation(t, srv, session, csrf, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base")
				return srv, env, session, csrf
			},
		},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			srv, env, session, csrf := sc.setup(t)

			// Simulate a previous partial sync where Codex was blocked after
			// its file was rejected: DSH wrote, Codex stayed unverified, and
			// last_sync is partial. The Codex files on disk already match the
			// desired rendering after the user fixed the path.
			mutateSyncState(t, srv, func(state *State) error {
				binding := state.Sync.ToolBindings["codex"]
				binding.Verified = false
				binding.Reason = "同步未成功，任务密钥已阻断；请重新同步工具配置。"
				state.Sync.ToolBindings["codex"] = binding
				state.LastSync = &ResultSummary{
					At:       "2026-12-29T02:40:00Z",
					Status:   SyncStatusPartial,
					Targets:  []string{"dsh", "codex"},
					Contents: []string{"models", "mcp"},
					Items: []SyncItemResult{
						{Tool: "dsh", Result: SyncResultUnchanged, KeyStatus: ToolKeyStatusAvailable},
						{Tool: "codex", Result: SyncResultBlocked, Reason: "model_catalog_json path is outside CODEX_HOME", KeyStatus: ToolKeyStatusBlocked, KeyDetail: binding.Reason},
					},
				}
				return nil
			})
			if _, _, allowed, _ := srv.runtime.authorizeToolKey("codex", false); allowed {
				t.Fatal("blocked codex binding was authorized before recheck")
			}

			selection := syncBody([]string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", "")
			code, payload := syncPreviewCall(t, srv, session, csrf, selection)
			if code != http.StatusOK {
				t.Fatalf("preview code=%d payload=%v", code, payload)
			}
			preview := decodeSyncPreview(t, payload)
			if preview.Preview == nil || preview.Preview.HasChanges || preview.Preview.Changes != 0 {
				t.Fatalf("preview = %+v", preview.Preview)
			}
			if !preview.Preview.RecheckRequired {
				t.Fatalf("preview recheck_required = false: %+v", preview.Preview)
			}
			if preview.ConfirmToken == "" {
				t.Fatalf("preview returned no confirm token: %+v", payload)
			}

			// Rechecking the unchanged preview rotates the token instead of
			// dropping into the "no token" no-op path.
			code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", preview.ConfirmToken))
			if code != http.StatusOK {
				t.Fatalf("recheck code=%d payload=%v", code, payload)
			}
			recheck := decodeSyncPreview(t, payload)
			if !recheck.Unchanged || recheck.ConfirmToken == "" || recheck.ConfirmToken == preview.ConfirmToken {
				t.Fatalf("recheck = %+v message=%q", recheck, recheck.Message)
			}
			if recheck.Preview == nil || !recheck.Preview.RecheckRequired {
				t.Fatalf("recheck preview = %+v", recheck.Preview)
			}

			before := snapshotSyncHome(t, env.cfg.Home)
			code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": recheck.ConfirmToken})
			if code != http.StatusOK {
				t.Fatalf("apply code=%d payload=%v", code, payload)
			}
			op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
			if op["status"] != "done" {
				t.Fatalf("operation = %v", op)
			}
			assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))

			state := mustSyncState(t, srv)
			if binding := state.Sync.ToolBindings["codex"]; !binding.Verified || binding.Reason != "" {
				t.Fatalf("codex binding after recheck = %+v", binding)
			}
			if state.LastSync == nil || state.LastSync.Status != SyncStatusUnchanged {
				t.Fatalf("last_sync after recheck = %+v", state.LastSync)
			}
			for _, item := range state.LastSync.Items {
				if item.Tool == "codex" && item.KeyStatus != ToolKeyStatusAvailable {
					t.Fatalf("codex last_sync item after recheck = %+v", item)
				}
			}
			if _, _, allowed, reason := srv.runtime.authorizeToolKey("codex", false); !allowed {
				t.Fatalf("codex authorize after recheck denied: %s", reason)
			}
			view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
			if availability := keyAvailabilityByTool(view)["codex"]; availability.Status != ToolKeyStatusAvailable {
				t.Fatalf("codex availability after recheck = %+v", availability)
			}

			// Once verified again, the unchanged preview no longer offers a
			// recheck token.
			code, payload = syncPreviewCall(t, srv, session, csrf, selection)
			if code != http.StatusOK {
				t.Fatalf("follow-up preview code=%d payload=%v", code, payload)
			}
			settled := decodeSyncPreview(t, payload)
			if settled.ConfirmToken != "" || settled.Preview == nil || settled.Preview.RecheckRequired || settled.Preview.HasChanges {
				t.Fatalf("follow-up preview = %+v", settled)
			}
		})
	}
}
