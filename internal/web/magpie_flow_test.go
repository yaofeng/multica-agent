package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMagpieKeyAndGatewayRawBodyNeverLeak(t *testing.T) {
	const tail = "UNIQUEKEYTAIL7f3a9c"
	const rawMarker = "GATEWAY_RAW_BODY_MARKER"
	key := "sk-synthetic-" + tail
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"bad key ` + tail + ` ` + rawMarker + `"}}`))
	})
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": key,
	})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("query code=%d payload=%v", code, payload)
	}
	rawQuery, _ := json.Marshal(payload)
	result := decodeMagpieResultView(t, payload)
	if result.QueryFailure == nil || result.QueryFailure.Class != FailureCredentialRejected {
		t.Fatalf("query failure = %+v", result.QueryFailure)
	}
	if result.Query != nil {
		t.Fatalf("failed query kept old result: %+v", result.Query)
	}
	code, modelsPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if code != http.StatusOK || modelsPayload["ok"] != false {
		t.Fatalf("refresh code=%d payload=%v", code, modelsPayload)
	}
	rawModels, _ := json.Marshal(modelsPayload)
	page := pageHTML(t, srv, session)
	api := apiJSONCallGet(t, srv, session, "/api/magpie")
	rawAPI, _ := json.Marshal(api)
	stateRaw, err := os.ReadFile(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	var checkedFiles []string
	checkedFiles = append(checkedFiles, string(rawQuery), string(rawModels), page, string(rawAPI), string(stateRaw), env.stderr.String(), env.stdout.String())
	contract := RuntimeContractForHome(srv.cfg.Home)
	for _, path := range []string{contract.Marker, contract.Pending, contract.Lock} {
		if raw, err := os.ReadFile(path); err == nil {
			checkedFiles = append(checkedFiles, string(raw))
		}
	}
	for i, text := range checkedFiles {
		if strings.Contains(text, tail) || strings.Contains(text, key) || strings.Contains(text, rawMarker) {
			t.Errorf("output %d leaked credential tail or gateway raw body", i)
		}
	}
	if strings.Contains(page, "<script>") || strings.Contains(page, "document.cookie") {
		t.Fatal("page uses forbidden inline script or cookie")
	}
}

func TestMagpieReadOnlyKeyShowsBlockingCopy(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(
		`{"name":"只读密钥","version":"v9.9","readOnly":true,"models":[],"tiers":{},"limits":[],"topModels":[],"usage":{}}`,
		`{"data":[]}`,
	))
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	session, csrf := newBAPISession(t, srv)
	code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-readonly-key",
	})
	if code != http.StatusOK {
		t.Fatalf("save code = %d", code)
	}
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("query code=%d payload=%v", code, payload)
	}
	view := decodeMagpieResultView(t, payload)
	if view.Query == nil || !view.Query.ReadOnly {
		t.Fatalf("readonly query view = %+v", view.Query)
	}
	if view.ReadOnlyTag != MagpieReadOnlyTag || view.ReadOnlyNote != MagpieReadOnlyNote {
		t.Fatalf("readonly status = tag %q note %q", view.ReadOnlyTag, view.ReadOnlyNote)
	}
	html := payload["query_html"].(string)
	if !strings.Contains(html, "只读") || !strings.Contains(html, "只读密钥只能查看信息和用量，不能用于同步") {
		t.Errorf("query html missing readonly copy:\n%s", html)
	}
	statusHTML := payload["status_html"].(string)
	if !strings.Contains(statusHTML, `<span class="tag">`+MagpieReadOnlyTag+`</span>`) {
		t.Errorf("status html missing readonly marker:\n%s", statusHTML)
	}
	if strings.Contains(statusHTML, MagpieReadOnlyNote) {
		t.Errorf("status html repeats readonly note moved to usage card:\n%s", statusHTML)
	}
	page := pageHTML(t, srv, session)
	if !strings.Contains(page, "只读密钥只能查看信息和用量，不能用于同步") {
		t.Errorf("page missing readonly copy")
	}
}

func TestMagpieQueryFailureReplacesOldResultAndRefreshIsIndependent(t *testing.T) {
	var mu sync.Mutex
	queryStatus := http.StatusOK
	modelsStatus := http.StatusOK
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		qStatus, mStatus := queryStatus, modelsStatus
		mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/v1/magpie/me") {
			if qStatus != http.StatusOK {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(qStatus)
				_, _ = w.Write([]byte(`{"error":"raw query failure marker"}`))
				return
			}
			magpieWriteJSON(w, http.StatusOK, magpieTestQueryBody)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			if mStatus != http.StatusOK {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(mStatus)
				_, _ = w.Write([]byte(`{"error":"raw models failure marker"}`))
				return
			}
			magpieWriteJSON(w, http.StatusOK, magpieTestModelsBody)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	session, csrf := newBAPISession(t, srv)
	apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-independent-key",
	})
	_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if payload["ok"] != true {
		t.Fatalf("initial query = %v", payload)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if payload["ok"] != true {
		t.Fatalf("initial refresh = %v", payload)
	}

	// Models failure replaces only the model result and explains the failure.
	mu.Lock()
	modelsStatus = http.StatusInternalServerError
	mu.Unlock()
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("models failure code=%d payload=%v", code, payload)
	}
	view := decodeMagpieResultView(t, payload)
	if view.Models != nil || view.ModelsFailure == nil || view.ModelsFailure.Class != FailureServerError {
		t.Fatalf("models failure view = %+v / %+v", view.Models, view.ModelsFailure)
	}
	if view.Query == nil || view.Query.Name != "示***" || view.QueryFailure != nil {
		t.Fatalf("models failure disturbed query result: %+v / %+v", view.Query, view.QueryFailure)
	}
	modelsHTML := payload["models_html"].(string)
	if !strings.Contains(modelsHTML, "重试") || !strings.Contains(modelsHTML, "服务端错误") {
		t.Errorf("models failure html missing retry/reason:\n%s", modelsHTML)
	}
	if strings.Contains(modelsHTML, "demo/base") || strings.Contains(modelsHTML, "raw models failure marker") {
		t.Errorf("models failure reused old data or leaked body:\n%s", modelsHTML)
	}
	page := pageHTML(t, srv, session)
	if !strings.Contains(page, "示***") || !strings.Contains(page, "服务端错误") {
		t.Errorf("page did not show query success beside models failure")
	}

	// Query failure replaces the old query result; models result stays apart.
	mu.Lock()
	queryStatus = http.StatusUnauthorized
	modelsStatus = http.StatusOK
	mu.Unlock()
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if payload["ok"] != true {
		t.Fatalf("models recovery = %v", payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("query failure code=%d payload=%v", code, payload)
	}
	view = decodeMagpieResultView(t, payload)
	if view.Query != nil || view.QueryFailure == nil || view.QueryFailure.Class != FailureCredentialRejected {
		t.Fatalf("query failure view = %+v / %+v", view.Query, view.QueryFailure)
	}
	if view.Models == nil || len(view.Models.Models) != 1 {
		t.Fatalf("query failure disturbed models result: %+v", view.Models)
	}
	queryHTML := payload["query_html"].(string)
	if !strings.Contains(queryHTML, "重试") || strings.Contains(queryHTML, "示***") || strings.Contains(queryHTML, "raw query failure marker") {
		t.Errorf("query failure html reused old data or leaked body:\n%s", queryHTML)
	}
	page = pageHTML(t, srv, session)
	if strings.Contains(page, "示***") && strings.Contains(page, "查询成功") {
		t.Error("page still showed old query success after failure")
	}
	if !strings.Contains(page, "demo/base") || !strings.Contains(page, "凭据被拒") {
		t.Error("page did not keep model catalog alongside query failure")
	}
}

func TestMagpieConcurrentBindingChangeRejectsStaleResult(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/magpie/me") {
			once.Do(func() { close(entered) })
			<-release
		}
		magpieWriteJSON(w, http.StatusOK, magpieTestQueryBody)
	})
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-before-change",
	})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, payload)
	}
	type response struct {
		code int
		body []byte
	}
	done := make(chan response, 1)
	go func() {
		req := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:18443/api/magpie/key/query", bytes.NewReader([]byte(`{}`)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Origin", "https://127.0.0.1:18443")
		req.Header.Set("X-CSRF-Token", csrf)
		req.AddCookie(session)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		done <- response{code: rec.Code, body: append([]byte(nil), rec.Body.Bytes()...)}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("query did not reach gateway")
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-after-change",
	})
	if code != http.StatusOK {
		close(release)
		t.Fatalf("concurrent save code=%d payload=%v", code, payload)
	}
	close(release)
	var result response
	select {
	case result = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("query request did not finish")
	}
	if result.code != http.StatusOK {
		t.Fatalf("query status = %d body=%s", result.code, result.body)
	}
	var queryPayload map[string]any
	if err := json.Unmarshal(result.body, &queryPayload); err != nil {
		t.Fatal(err)
	}
	if queryPayload["ok"] != false {
		t.Fatalf("stale query reported ok: %v", queryPayload)
	}
	view := decodeMagpieResultView(t, queryPayload)
	if view.Query != nil || view.QueryFailure == nil || view.QueryFailure.Class != "连接已变化" {
		t.Fatalf("stale query result = query %+v failure %+v", view.Query, view.QueryFailure)
	}
	if strings.Contains(string(result.body), "示***") || strings.Contains(string(result.body), "demo/base") {
		t.Fatal("stale query response exposed old data")
	}
	api := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
	if api.Query != nil || api.QueryFailure != nil {
		t.Fatalf("stale result was cached: %+v / %+v", api.Query, api.QueryFailure)
	}

	// The new binding works normally.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("query with new key failed: %v", payload)
	}
}

func TestMagpieManualRecoveryStatesAndBlockedOperations(t *testing.T) {
	t.Run("marker and state mismatch", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.AllowedTargets = []string{g.target}
		})
		session, csrf := newBAPISession(t, srv)
		code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-mismatch-key",
		})
		if code != http.StatusOK {
			t.Fatalf("save code = %d", code)
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		marker, exists, err := LoadTakeoverMarker(paths.Marker)
		if err != nil || !exists {
			t.Fatalf("marker exists=%v err=%v", exists, err)
		}
		if _, err := WriteTakeoverMarkerForService(paths.Marker, marker, exists, srv.cfg.Profile, ServiceMagpie, ConnectionModeInherited); err != nil {
			t.Fatal(err)
		}
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Label != "需人工恢复" || !view.Status.ManualRecovery || view.Status.RecoveryAction == "" {
			t.Fatalf("mismatch view = %+v", view.Status)
		}
		page := pageHTML(t, srv, session)
		if !strings.Contains(page, "需人工恢复") || !strings.Contains(page, "takeover.json") {
			t.Error("mismatch page missing manual recovery copy")
		}
		beforeRequests := len(g.requestSnapshot())
		_, queryPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		result := decodeMagpieResultView(t, queryPayload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "需人工恢复" {
			t.Fatalf("mismatch query failure = %+v", result.QueryFailure)
		}
		if len(g.requestSnapshot()) != beforeRequests {
			t.Fatal("mismatch query contacted gateway")
		}
		snapshotBefore, _ := srv.runtime.store.Snapshot()
		code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-mismatch-key-2",
		})
		if code != http.StatusConflict {
			t.Fatalf("mismatch save code=%d, want 409", code)
		}
		snapshotAfter, _ := srv.runtime.store.Snapshot()
		if snapshotAfter.Revision != snapshotBefore.Revision {
			t.Fatal("mismatch save changed state")
		}
	})
	t.Run("corrupt marker at startup", func(t *testing.T) {
		srv, env := startBEnv(t, func(env *testEnv) {
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.Marker, []byte("{corrupt"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Label != "需人工恢复" || !view.Status.ManualRecovery {
			t.Fatalf("corrupt marker view = %+v", view.Status)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("corrupt marker query code = %d payload=%v", code, payload)
		}
		result := decodeMagpieResultView(t, payload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "需人工恢复" {
			t.Fatalf("corrupt marker query failure = %+v", result.QueryFailure)
		}
		if srv.runtime.recoveryErr() == nil {
			t.Fatal("corrupt marker did not set startup recovery")
		}
		_ = env
	})
	t.Run("pending journal", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		paths := RuntimeContractForHome(env.cfg.Home)
		if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(paths.Pending, []byte("{pending"), 0o600); err != nil {
			t.Fatal(err)
		}
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Label != "需人工恢复" || !strings.Contains(view.Status.Reason, "模式切换") {
			t.Fatalf("pending view = %+v", view.Status)
		}
		_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		result := decodeMagpieResultView(t, payload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "需人工恢复" {
			t.Fatalf("pending query failure = %+v", result.QueryFailure)
		}
	})
	t.Run("corrupt state", func(t *testing.T) {
		srv, _ := startBEnv(t, func(env *testEnv) {
			if err := os.WriteFile(env.cfg.StateFile, []byte("{not-json"), 0o600); err != nil {
				t.Fatal(err)
			}
		})
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Label != "需人工恢复" || !view.Status.ManualRecovery || !strings.Contains(view.Status.Reason, "运行标记") && !strings.Contains(view.Status.Reason, "状态") {
			t.Fatalf("corrupt state view = %+v", view.Status)
		}
		_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		result := decodeMagpieResultView(t, payload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "需人工恢复" {
			t.Fatalf("corrupt state query failure = %+v", result.QueryFailure)
		}
		code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": "https://magpie.example", "api_key": "synthetic-key",
		})
		if code != http.StatusConflict {
			t.Fatalf("corrupt state save code=%d, want 409", code)
		}
	})
	t.Run("lock busy page is read-only", func(t *testing.T) {
		var holder *RuntimeLock
		srv, _ := startBEnv(t, func(env *testEnv) {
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
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if !view.Status.LockHeld || view.Status.LockMessage != "另一个入口持有运行锁；当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。" {
			t.Fatalf("lock busy view = %+v", view.Status)
		}
		if view.Status.State == MagpieStateRecovery {
			t.Fatalf("lock busy collapsed into manual recovery: %+v", view.Status)
		}
		_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		result := decodeMagpieResultView(t, payload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "运行锁占用" || result.QueryFailure.NextStep != "请等待另一个入口结束后重启服务。" {
			t.Fatalf("lock busy query failure = %+v", result.QueryFailure)
		}
		code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": "https://magpie.example", "api_key": "synthetic-key",
		})
		if code != http.StatusConflict {
			t.Fatalf("lock busy save code=%d, want 409", code)
		}
	})
}

func TestMagpieAPIRoutesRequireSessionAndCSRF(t *testing.T) {
	srv, _ := newTestServer(t)
	for _, route := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/magpie"},
		{http.MethodPost, "/api/magpie/connection/preview"},
		{http.MethodPost, "/api/magpie/connection/save"},
		{http.MethodPost, "/api/magpie/connection/clear/confirm"},
		{http.MethodPost, "/api/magpie/connection/clear"},
		{http.MethodPost, "/api/magpie/connection/restore/confirm"},
		{http.MethodPost, "/api/magpie/connection/restore"},
		{http.MethodPost, "/api/magpie/key/query"},
		{http.MethodPost, "/api/magpie/models/refresh"},
		{http.MethodGet, "/api/sync"},
		{http.MethodPost, "/api/sync/preview"},
		{http.MethodPost, "/api/sync/apply"},
		{http.MethodGet, "/api/sync/operations/missing"},
		{http.MethodPost, "/api/sync/confirm/cancel"},
	} {
		headers := map[string]string{}
		if route.method == http.MethodPost {
			headers["Origin"] = "https://127.0.0.1:18443"
		}
		rec := performRequest(srv, route.method, route.path, nil, headers)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s unauthenticated status = %d, want 401", route.method, route.path, rec.Code)
		}
	}
	session, csrf := newBAPISession(t, srv)
	for _, path := range []string{
		"/api/magpie/connection/preview", "/api/magpie/connection/save",
		"/api/magpie/connection/clear/confirm", "/api/magpie/connection/clear",
		"/api/magpie/connection/restore/confirm", "/api/magpie/connection/restore",
		"/api/magpie/key/query", "/api/magpie/models/refresh",
		"/api/sync/preview", "/api/sync/apply", "/api/sync/confirm/cancel",
	} {
		rec := performRequest(srv, http.MethodPost, path, nil, map[string]string{
			"Origin": "https://127.0.0.1:18443", "Content-Type": "application/json", "X-CSRF-Token": "wrong",
		}, session)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s bad CSRF status = %d, want 403", path, rec.Code)
		}
	}
	// Unauthenticated page redirects to login; authenticated page is real.
	redirect := performRequest(srv, http.MethodGet, "/magpie", nil, nil)
	if redirect.Code != http.StatusSeeOther || redirect.Header().Get("Location") != "/" {
		t.Fatalf("unauthenticated /magpie status=%d location=%q", redirect.Code, redirect.Header().Get("Location"))
	}
	page := performRequest(srv, http.MethodGet, "/magpie", nil, nil, session)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "Magpie") || strings.Contains(page.Body.String(), "尚未开放") {
		t.Fatalf("authenticated /magpie status=%d", page.Code)
	}
	if !strings.Contains(page.Body.String(), csrf) {
		t.Error("page CSRF meta/hidden input missing session token")
	}
}

func TestMagpieFrontendStaticChecks(t *testing.T) {
	rawPage, err := os.ReadFile(filepath.Join("templates", "magpie.html"))
	if err != nil {
		t.Fatal(err)
	}
	page := string(rawPage)
	for _, want := range []string{
		`id="magpie-query-button"`, `aria-label="刷新页面"`, `id="magpie-query-result"`, `id="magpie-models-result"`, `id="magpie-more"`,
		`id="magpie-confirm-dialog"`, `确认 Magpie 操作`, `id="magpie-confirm-cancel" autofocus`,
		`id="magpie-page"`, `data-magpie-retry="query"`, `data-magpie-retry="models"`, `data-magpie-retry="startup"`,
		`/sync`, `只读密钥只能查看信息和用量，不能用于同步`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("magpie.html missing %q", want)
		}
	}
	rawJS, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(rawJS)
	if count := countTopLevelIIFEs(script); count != 1 {
		t.Fatalf("app.js top-level IIFEs = %d", count)
	}
	if count := strings.Count(script, "initMagpie();"); count != 1 {
		t.Fatalf("app.js initMagpie call count = %d", count)
	}
	if count := strings.Count(script, "initSync();"); count != 1 {
		t.Fatalf("app.js initSync call count = %d", count)
	}
	for _, forbidden := range []string{"localStorage", "sessionStorage", "document.cookie"} {
		if strings.Contains(script, forbidden) {
			t.Errorf("app.js must not persist via %s", forbidden)
		}
	}
	for _, want := range []string{
		`function initMagpie()`, `function runRefresh()`, `setResultProgress(queryResult, "正在查询密钥…")`,
		`setResultProgress(modelsResult, "正在刷新模型目录…")`, `applyConnectionView(data.view)`,
		`/api/magpie/mcp/directory`, `runRefresh`,
		`setResultProgress(modelsResult, "正在刷新模型目录…")`,
		`container.textContent = ""`, `confirmCancel.focus()`,
		`/api/magpie/connection/preview`, `/api/magpie/connection/save`,
		`/api/magpie/connection/clear/confirm`, `/api/magpie/connection/clear`,
		`/api/magpie/connection/restore/confirm`, `/api/magpie/connection/restore`,
		`/api/magpie/key/query`, `/api/magpie/models/refresh`,
		`/api/magpie/confirm/cancel`, `/api/magpie/startup-render/retry`,
		`/api/multica/confirm/cancel`, `window.location.reload()`,
		`function initOverviewMagpie()`, `initOverviewMagpie();`,
		`data-overview-magpie-retry`, `data-magpie-retry`, `"重试"`, `window.location.assign("/")`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
}

func TestMagpiePageNoInlineScriptOrStyle(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, nil)
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/magpie", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /magpie status = %d", rec.Code)
	}
	body := rec.Body.String()
	if strings.Contains(body, "<script>") || strings.Contains(body, " style=") || strings.Contains(body, "onclick=") {
		t.Fatal("magpie page contains inline script/style/handler")
	}
	assertSecurityHeaders(t, rec, "/magpie")
}

func TestMagpieManualRecoveryNoteFollowsActualMode(t *testing.T) {
	t.Run("takeover mismatch shows takeover note", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.AllowedTargets = []string{g.target}
		})
		session, csrf := newBAPISession(t, srv)
		code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-recovery-takeover-key",
		})
		if code != http.StatusOK {
			t.Fatalf("save code = %d", code)
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		marker, exists, err := LoadTakeoverMarker(paths.Marker)
		if err != nil || !exists {
			t.Fatalf("marker exists=%v err=%v", exists, err)
		}
		if _, err := WriteTakeoverMarkerForService(paths.Marker, marker, exists, srv.cfg.Profile, ServiceMagpie, ConnectionModeInherited); err != nil {
			t.Fatal(err)
		}
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Mode != ConnectionModeTakeover {
			t.Fatalf("takeover mismatch view = %+v", view.Status)
		}
		if view.NoSyncScopeText != MagpieTakeoverNoScopeText {
			t.Fatalf("takeover mismatch NoSyncScopeText = %q", view.NoSyncScopeText)
		}
		if page := pageHTML(t, srv, session); !strings.Contains(page, MagpieTakeoverNoScopeText) {
			t.Fatal("takeover mismatch page missing takeover note")
		}
	})

	t.Run("inherited mismatch hides takeover note", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		paths := RuntimeContractForHome(env.cfg.Home)
		if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, srv.cfg.Profile, ServiceMagpie, RuntimeModeTakeover); err != nil {
			t.Fatal(err)
		}
		session, _ := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Mode != ConnectionModeInherited {
			t.Fatalf("inherited mismatch view = %+v", view.Status)
		}
		if view.NoSyncScopeText != "" {
			t.Fatalf("inherited mismatch NoSyncScopeText = %q", view.NoSyncScopeText)
		}
		if page := pageHTML(t, srv, session); strings.Contains(page, MagpieTakeoverNoScopeText) {
			t.Fatal("inherited mismatch page showed takeover note")
		}
	})

	t.Run("disabled mismatch hides takeover note", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.AllowedTargets = []string{g.target}
		})
		session, csrf := newBAPISession(t, srv)
		apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-recovery-disabled-key",
		})
		_, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
		token, _ := confirm["confirm_token"].(string)
		code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
		if code != http.StatusOK {
			t.Fatalf("clear code = %d", code)
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		marker, exists, err := LoadTakeoverMarker(paths.Marker)
		if err != nil || !exists {
			t.Fatalf("marker exists=%v err=%v", exists, err)
		}
		if _, err := WriteTakeoverMarkerForService(paths.Marker, marker, exists, srv.cfg.Profile, ServiceMagpie, ConnectionModeInherited); err != nil {
			t.Fatal(err)
		}
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateRecovery || view.Status.Mode != ConnectionModeDisabled {
			t.Fatalf("disabled mismatch view = %+v", view.Status)
		}
		if view.NoSyncScopeText != "" {
			t.Fatalf("disabled mismatch NoSyncScopeText = %q", view.NoSyncScopeText)
		}
		if page := pageHTML(t, srv, session); strings.Contains(page, MagpieTakeoverNoScopeText) {
			t.Fatal("disabled mismatch page showed takeover note")
		}
	})
}

func TestMagpieTransactionsPreserveMulticaProfileCleanupRecord(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	paths := RuntimeContractForHome(env.cfg.Home)
	cleanup := RuntimeProfileCleanup{
		Version:     1,
		Service:     ServiceMultica,
		Profile:     "main",
		TokenDigest: strings.Repeat("a", 64),
		RequestedAt: "2026-12-23T08:30:00Z",
	}
	if err := WriteRuntimeProfileCleanup(paths.Cleanup, cleanup); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(paths.Cleanup)
	if err != nil {
		t.Fatal(err)
	}
	assertCleanupUntouched := func(step string) {
		t.Helper()
		after, readErr := os.ReadFile(paths.Cleanup)
		if readErr != nil {
			t.Fatalf("%s: cleanup record missing: %v", step, readErr)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("%s: cleanup record changed:\nbefore=%s\nafter=%s", step, before, after)
		}
		loaded, exists, loadErr := LoadRuntimeProfileCleanup(paths.Cleanup)
		if loadErr != nil || !exists || loaded != cleanup {
			t.Fatalf("%s: cleanup record = %+v exists=%v err=%v", step, loaded, exists, loadErr)
		}
	}
	checkOK := func(step string, code int, payload map[string]any) {
		t.Helper()
		if code != http.StatusOK {
			t.Fatalf("%s code=%d payload=%v", step, code, payload)
		}
		assertCleanupUntouched(step)
	}
	session, csrf := newBAPISession(t, srv)

	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-cleanup-key-1",
	})
	checkOK("save", code, payload)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-cleanup-key-2",
	})
	checkOK("save second key", code, payload)

	_, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	token, _ := confirm["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
	checkOK("clear", code, payload)

	_, confirm = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore/confirm", map[string]any{})
	token, _ = confirm["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore", map[string]any{"confirm_token": token})
	checkOK("restore", code, payload)
}
