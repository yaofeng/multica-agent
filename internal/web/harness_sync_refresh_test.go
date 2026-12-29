package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestSyncPreviewBlocksSourceRefreshFailuresAndRebuildsFromNewSnapshot covers
// the two stale-snapshot paths from the Harness sync flow: a timeout while
// querying the task key and a 5xx while refreshing the model catalog. Both
// must refuse to issue a confirm token, leave tool files untouched, and after
// retry succeed diff against the new gateway snapshot.
func TestSyncPreviewBlocksSourceRefreshFailuresAndRebuildsFromNewSnapshot(t *testing.T) {
	var failKey, failModels atomic.Bool
	var modelsMu sync.Mutex
	modelsBody := magpieTestModelsBody
	getModelsBody := func() string {
		modelsMu.Lock()
		defer modelsMu.Unlock()
		return modelsBody
	}
	setModelsBody := func(body string) {
		modelsMu.Lock()
		modelsBody = body
		modelsMu.Unlock()
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/magpie/me"):
			if failKey.Load() {
				time.Sleep(250 * time.Millisecond)
				magpieWriteJSON(w, http.StatusOK, magpieTestQueryBody)
				return
			}
			magpieWriteJSON(w, http.StatusOK, magpieTestQueryBody)
		case strings.HasSuffix(r.URL.Path, "/v1/models"):
			if failModels.Load() {
				magpieWriteJSON(w, http.StatusServiceUnavailable, `{"error":"models unavailable"}`)
				return
			}
			magpieWriteJSON(w, http.StatusOK, getModelsBody())
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	g := newMagpieTestGateway(t, handler)
	srv, env := startSyncTestEnv(t, g, func(env *testEnv) {
		env.cfg.MagpieTimeout = 80 * time.Millisecond
	})
	session, csrf := newBAPISession(t, srv)

	// Preload successful old key/model snapshots and an old preview.
	syncQueryAndRefresh(t, srv, session, csrf)
	selection := syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/base", "")
	code, payload := syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusOK || payload["confirm_token"] == nil {
		t.Fatalf("initial preview code=%d payload=%v", code, payload)
	}
	initialJSON, _ := json.Marshal(payload)
	if strings.Contains(string(initialJSON), "demo/new") {
		t.Fatal("initial preview unexpectedly contained the newer model")
	}
	before := snapshotSyncHome(t, env.cfg.Home)

	// Path 1: key query times out. The old query snapshot must not be reused.
	failKey.Store(true)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false || payload["failure"] == nil {
		t.Fatalf("timed-out key query code=%d payload=%v", code, payload)
	}
	if failure, _ := payload["failure"].(map[string]any); failure["class"] != FailureTimeout {
		t.Fatalf("timed-out key query failure = %v", payload["failure"])
	}
	code, payload = syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusConflict || payload["failure"] == nil || payload["confirm_token"] != nil {
		t.Fatalf("preview after key timeout code=%d payload=%v", code, payload)
	}
	if failure, _ := payload["failure"].(map[string]any); failure["class"] != FailureTimeout {
		t.Fatalf("preview after key timeout failure = %v", payload["failure"])
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))

	// Recover key query, then path 2: model refresh returns 5xx while an old
	// model snapshot is still cached.
	failKey.Store(false)
	failModels.Store(true)
	syncQueryAndRefreshExpectModelsFailure(t, srv, session, csrf)
	code, payload = syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusConflict || payload["failure"] == nil || payload["confirm_token"] != nil {
		t.Fatalf("preview after models 5xx code=%d payload=%v", code, payload)
	}
	if failure, _ := payload["failure"].(map[string]any); failure["class"] != FailureServerError {
		t.Fatalf("preview after models 5xx failure = %v", payload["failure"])
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))

	// Retry succeeds with a new model catalog and regenerates the diff from it.
	failModels.Store(false)
	setModelsBody(`{"data":[{"id":"demo/new","display_name":"新模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text"]}]}`)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("retry key query code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("retry models refresh code=%d payload=%v", code, payload)
	}
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, "demo/new", ""))
	if code != http.StatusOK || payload["confirm_token"] == nil {
		t.Fatalf("retry preview code=%d payload=%v", code, payload)
	}
	retryJSON, _ := json.Marshal(payload)
	if !strings.Contains(string(retryJSON), "demo/new") {
		t.Fatalf("retry preview did not use the new model snapshot: %s", retryJSON)
	}
}

func syncQueryAndRefreshExpectModelsFailure(t *testing.T, srv *Server, session *http.Cookie, csrf string) {
	t.Helper()
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("key query code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false || payload["failure"] == nil {
		t.Fatalf("failing models refresh code=%d payload=%v", code, payload)
	}
	if failure, _ := payload["failure"].(map[string]any); failure["class"] != FailureServerError {
		t.Fatalf("failing models refresh failure = %v", payload["failure"])
	}
}
