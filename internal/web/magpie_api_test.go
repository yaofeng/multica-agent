package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

const magpieTestQueryBody = `{
  "name":"示例网关","version":"v1.0","readOnly":false,
  "models":[{"id":"demo/base","label":"基础模型"}],
  "tiers":{"opus":"claude-opus","sonnet":"claude-sonnet","haiku":"claude-haiku"},
  "limits":[{"period":"total","tokens":10,"tokenLimit":100}],
  "topModels":[{"model":"demo/base","tokens":37}],
  "usage":{
    "today":{"calls":2,"errors":1,"input":10,"output":20,"cache_read":3,"cache_write":4,"cost":0.0012,"unpriced":1},
    "7d":{"calls":8,"errors":0,"input":64,"output":76,"cache_read":8,"cache_write":12,"cost":0.005},
    "30d":{"calls":12,"errors":2,"input":90,"output":130,"cache_read":20,"cache_write":20,"cost":0.008}
  }
}`

const magpieTestModelsBody = `{"data":[{"id":"demo/base","display_name":"基础模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text"]}]}`

func magpieDefaultGatewayHandler(queryBody, modelsBody string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/magpie/me"):
			magpieWriteJSON(w, http.StatusOK, queryBody)
		case strings.HasSuffix(r.URL.Path, "/v1/models"):
			magpieWriteJSON(w, http.StatusOK, modelsBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

func startMagpieBEnv(t *testing.T, g *magpieTestGateway, mutate func(*testEnv)) (*Server, *testEnv) {
	t.Helper()
	return startBEnv(t, func(env *testEnv) {
		if g != nil {
			g.configure(env)
		}
		if mutate != nil {
			mutate(env)
		}
	})
}

func decodeMagpieView(t *testing.T, payload map[string]any) MagpiePageView {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var view MagpiePageView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func decodeMagpieResultView(t *testing.T, payload map[string]any) MagpiePageView {
	t.Helper()
	raw, err := json.Marshal(payload["view"])
	if err != nil {
		t.Fatal(err)
	}
	var view MagpiePageView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func pageHTML(t *testing.T, srv *Server, session *http.Cookie) string {
	t.Helper()
	rec := performRequest(srv, http.MethodGet, "/magpie", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /magpie status = %d body=%s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestMagpieInheritedEnvPageQueryAndModelRefreshMemoryOnly(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	key := "sk-synthetic-inherited-key"
	startedAt := time.Date(2026, 12, 23, 16, 32, 0, 0, time.FixedZone("UTC+8", 8*3600))
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = nil
		env.cfg.Env = func(name string) string {
			switch name {
			case "MAGPIE_BASE_URL":
				return g.target + "/v1/"
			case "MAGPIE_API_KEY":
				return key
			}
			return ""
		}
		env.cfg.Now = func() time.Time { return startedAt }
	})
	session, csrf := newBAPISession(t, srv)

	view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
	if view.Status.State != MagpieStateInherited || view.Status.Label != "使用环境配置" {
		t.Fatalf("inherited view status = %+v", view.Status)
	}
	if view.Target != g.target || view.TargetInput != g.target || !view.KeyConfigured || view.KeySource != "环境变量" {
		t.Fatalf("inherited view = %+v", view)
	}
	html := pageHTML(t, srv, session)
	for _, want := range []string{
		"使用环境配置", `value="` + g.target + `"`, "当前地址</dt><dd><code id=\"magpie-normalized-target\">" + g.target + "</code></dd>",
		"服务根地址</dt><dd><code>" + g.target + "</code></dd>", "网关版本</dt><dd><b id=\"magpie-gateway-version\">尚未查询</b></dd>",
		"已配置", "环境变量", "已配置密钥，尚未查询", "页面会自动查询名称、用量与额度。",
		"已配置密钥，尚未刷新模型目录", "页面会自动刷新可用模型、上下文窗口与输出上限。",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("inherited page missing %q", want)
		}
	}
	if strings.Contains(html, "未配置 Magpie") {
		t.Error("inherited page showed unconfigured status")
	}

	before, _ := srv.runtime.store.Snapshot()
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("query code=%d payload=%v", code, payload)
	}
	resultView := decodeMagpieResultView(t, payload)
	if resultView.Query == nil {
		t.Fatalf("query view missing in payload: %v", payload)
	}
	q := resultView.Query
	if q.At != "2026-12-23 16:32 UTC+8" || q.Status != "查询成功" || q.Name != "示***" || q.Version != "v1.0" || q.ReadOnly {
		t.Fatalf("query view = %+v", q)
	}
	if len(q.Usage) != 3 || q.Usage[0].Total != "37" || q.Usage[0].Calls != "2" || q.Usage[0].Errors != "1" {
		t.Fatalf("usage = %+v", q.Usage)
	}
	if resultView.QueryFailure != nil {
		t.Fatalf("unexpected query failure: %+v", resultView.QueryFailure)
	}
	html = payload["query_html"].(string)
	for _, want := range []string{
		"2026-12-23 16:32 UTC+8 查询成功", "示***", "v1.0", "2 次", "37 tokens", "US$<wbr>0.0012",
		"<thead><tr><th>构成</th><th class=\"num\" data-magpie-period=\"today\">今天</th><th class=\"num\" data-magpie-period=\"7d\">近 7 天</th><th class=\"num\" data-magpie-period=\"30d\">近 30 天</th></tr></thead>",
		"<tr data-magpie-metric=\"input\"><th scope=\"row\">输入</th><td class=\"num\">10</td><td class=\"num\">64</td><td class=\"num\">90</td></tr>",
		"<tr data-magpie-metric=\"errors\"><th scope=\"row\">错误</th><td class=\"num\">1</td><td class=\"num\">0</td><td class=\"num\">2</td></tr>",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("query html missing %q", want)
		}
	}
	if strings.Contains(html, "unpriced") {
		t.Error("query html leaked unpriced")
	}

	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/models/refresh", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("refresh code=%d payload=%v", code, payload)
	}
	resultView = decodeMagpieResultView(t, payload)
	if resultView.Models == nil || len(resultView.Models.Models) != 1 {
		t.Fatalf("models view = %+v", resultView.Models)
	}
	if resultView.Models.At != "2026-12-23 16:32 UTC+8" || resultView.Models.Status != "刷新成功" || resultView.Models.Models[0].Context != "32,768" {
		t.Fatalf("models = %+v", resultView.Models)
	}
	modelsHTML := payload["models_html"].(string)
	for _, want := range []string{"2026-12-23 16:32 UTC+8 刷新成功", "demo/base", "基础模型", "上下文 32,768", "最大输出 4,096", "文本"} {
		if !strings.Contains(modelsHTML, want) {
			t.Errorf("models html missing %q", want)
		}
	}
	requests := g.requestSnapshot()
	if len(requests) != 2 {
		t.Fatalf("gateway requests = %+v", requests)
	}
	if requests[0].Path != "/v1/magpie/me" || requests[1].Path != "/v1/models" {
		t.Fatalf("gateway paths = %q, %q", requests[0].Path, requests[1].Path)
	}
	for i, req := range requests {
		if len(req.Authorization) != 1 || req.Authorization[0] != "Bearer "+key {
			t.Errorf("request %d Authorization = %v", i, req.Authorization)
		}
	}
	after, _ := srv.runtime.store.Snapshot()
	if after.Revision != before.Revision || after.Connections != before.Connections {
		t.Fatalf("read-only query/refresh changed state: before=%+v after=%+v", before, after)
	}

	html = pageHTML(t, srv, session)
	for _, want := range []string{"2026-12-23 16:32 UTC+8 查询成功", "2026-12-23 16:32 UTC+8 刷新成功", "上下文 32,768"} {
		if !strings.Contains(html, want) {
			t.Errorf("cached page missing %q", want)
		}
	}

	// Results are memory-only: a new process shows the key-configured empty
	// states again.
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	session2, _ := newBAPISession(t, restarted)
	view = decodeMagpieView(t, apiJSONCallGet(t, restarted, session2, "/api/magpie"))
	if view.Query != nil || view.Models != nil || !view.KeyConfigured {
		t.Fatalf("restart retained memory results: %+v", view)
	}
	html = pageHTML(t, restarted, session2)
	for _, want := range []string{"已配置密钥，尚未查询", "页面会自动查询名称、用量与额度。", "已配置密钥，尚未刷新模型目录"} {
		if !strings.Contains(html, want) {
			t.Errorf("restart page missing %q", want)
		}
	}
}

func apiJSONCallGet(t *testing.T, srv *Server, session *http.Cookie, path string) map[string]any {
	t.Helper()
	rec := performRequest(srv, http.MethodGet, path, nil, map[string]string{"Accept": "application/json"}, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d body=%s", path, rec.Code, rec.Body.String())
	}
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMagpieUnconfiguredAndInvalidEnvStates(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	t.Run("unconfigured", func(t *testing.T) {
		srv, _ := startMagpieBEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateUnconfigured || view.Status.Label != "未配置 Magpie" || view.Target != "" || view.KeyConfigured {
			t.Fatalf("unconfigured view = %+v", view)
		}
		html := pageHTML(t, srv, session)
		for _, want := range []string{"未配置 Magpie", "配置", "保存连接", "配置密钥后才能查询用量与额度。", "配置密钥后才能显示模型目录。"} {
			if !strings.Contains(html, want) {
				t.Errorf("unconfigured page missing %q", want)
			}
		}
		if strings.Contains(html, "还没有配置 Magpie 密钥") {
			t.Errorf("unconfigured page still repeats the no-key how-to copy")
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK || payload["ok"] != false {
			t.Fatalf("query code=%d payload=%v", code, payload)
		}
		view = decodeMagpieResultView(t, payload)
		if view.Query != nil || view.QueryFailure == nil || view.QueryFailure.NextStep == "" {
			t.Fatalf("query failure view = %+v", view.QueryFailure)
		}
		if len(g.requestSnapshot()) != 0 {
			t.Fatal("unconfigured query contacted gateway")
		}
	})
	t.Run("invalid env target", func(t *testing.T) {
		srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = func(name string) string {
				if name == "MAGPIE_BASE_URL" {
					return "ftp://magpie.test"
				}
				if name == "MAGPIE_API_KEY" {
					return "synthetic-key"
				}
				return ""
			}
		})
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateInherited || view.Status.Label != "使用环境配置" || view.Status.Reason == "" {
			t.Fatalf("invalid env view = %+v", view)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK || payload["ok"] != false {
			t.Fatalf("query code=%d payload=%v", code, payload)
		}
		result := decodeMagpieResultView(t, payload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "配置无效" {
			t.Fatalf("query failure = %+v", result.QueryFailure)
		}
		if len(g.requestSnapshot()) != 0 {
			t.Fatal("invalid env target contacted gateway")
		}
	})
	t.Run("env target without key", func(t *testing.T) {
		srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
			env.cfg.Env = func(name string) string {
				if name == "MAGPIE_BASE_URL" {
					return g.target
				}
				return ""
			}
		})
		session, csrf := newBAPISession(t, srv)
		view := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if view.Status.State != MagpieStateInherited || view.KeyConfigured || view.KeySource != "未配置" {
			t.Fatalf("no-key inherited view = %+v", view)
		}
		html := pageHTML(t, srv, session)
		for _, want := range []string{"配置密钥后才能查询用量与额度。", "配置密钥后才能显示模型目录。"} {
			if !strings.Contains(html, want) {
				t.Errorf("no-key page missing %q", want)
			}
		}
		if strings.Contains(html, "还没有配置 Magpie 密钥") {
			t.Errorf("no-key page still repeats the no-key how-to copy")
		}
		_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		result := decodeMagpieResultView(t, payload)
		if result.QueryFailure == nil || result.QueryFailure.Class != "未配置密钥" {
			t.Fatalf("query failure = %+v", result.QueryFailure)
		}
		if len(g.requestSnapshot()) != 0 {
			t.Fatal("no-key query contacted gateway")
		}
	})
}

func TestMagpieSavePreviewConfirmAddressChangeAndCacheBinding(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	altTarget := g.target + "/alt"
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target, altTarget}
		env.cfg.ResolveHostIP = func(host string) ([]string, error) {
			if host == "unapproved.example" {
				return []string{"10.0.0.5"}, nil
			}
			return []string{"93.184.216.34"}, nil
		}
	})
	session, csrf := newBAPISession(t, srv)
	firstKey := "sk-synthetic-first-key"
	secondKey := "sk-synthetic-second-key"

	// Unallowlisted HTTP and /me target errors are local and never hit the gateway.
	_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": "http://magpie.test"})
	if payload["target_valid"] != false || !strings.Contains(payload["error"].(string), "MULTICA_WEB_ALLOWED_TARGETS") {
		t.Fatalf("http preview = %v", payload)
	}
	if _, hasToken := payload["confirm_token"]; hasToken {
		t.Fatalf("invalid preview issued token: %v", payload)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": g.target + "/me"})
	if payload["target_valid"] != false || payload["error"] != "请改填服务根地址。" || payload["suggestion"] != g.target {
		t.Fatalf("/me preview = %v", payload)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": "https://unapproved.example"})
	if payload["target_valid"] != false || payload["error"] != "目标不受信任：默认只允许公网 HTTPS 地址；如确需此目标，请部署者在核准名单中逐字列出。" {
		t.Fatalf("unapproved preview = %v", payload)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": "https://public.example"})
	if payload["target_valid"] != true || payload["normalized_after"] != "https://public.example" {
		t.Fatalf("public target without allowlist preview = %v", payload)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": altTarget + "/v1/"})
	if payload["target_valid"] != true || payload["normalized_after"] != altTarget {
		t.Fatalf("alt preview = %v", payload)
	}
	if _, hasToken := payload["confirm_token"]; hasToken {
		t.Fatalf("unconfigured preview issued address-change token: %v", payload)
	}
	if len(g.requestSnapshot()) != 0 {
		t.Fatal("preview contacted gateway")
	}

	// Save API strictly rejects default model fields.
	before, _ := srv.runtime.store.Snapshot()
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target + "/v1/", "api_key": firstKey, "default_model": "demo/base",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("default_model save code=%d payload=%v, want 400", code, payload)
	}
	afterReject, _ := srv.runtime.store.Snapshot()
	if afterReject.Revision != before.Revision || len(afterReject.Credentials) != 0 {
		t.Fatalf("rejected save modified state: %+v", afterReject)
	}

	// First save establishes takeover.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target + "/v1/", "api_key": firstKey,
	})
	if code != http.StatusOK {
		t.Fatalf("first save code=%d payload=%v", code, payload)
	}
	view := decodeMagpieView(t, payload)
	if view.Status.State != MagpieStateTakeover || view.Status.Label != "已接管" || view.Target != g.target || !view.KeyConfigured {
		t.Fatalf("takeover view = %+v", view)
	}
	if view.NoSyncScopeText != MagpieTakeoverNoScopeText {
		t.Fatalf("no sync scope text = %q", view.NoSyncScopeText)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	magpieConn := snapshot.Connections.Magpie
	if magpieConn.Mode != ConnectionModeTakeover || magpieConn.Saved == nil || magpieConn.Effective == nil ||
		!connectionRecordEqual(magpieConn.Saved, magpieConn.Effective) {
		t.Fatalf("saved state = %+v", magpieConn)
	}
	if magpieConn.Saved.Target != mustTarget(t, g.target) || magpieConn.Saved.Profile != "" || magpieConn.Saved.DefaultModel != "" ||
		magpieConn.Saved.CredentialField != magpieKeyField || magpieConn.Saved.CredentialVersion != 1 {
		t.Fatalf("saved record = %+v", magpieConn.Saved)
	}
	marker, exists, err := LoadTakeoverMarker(RuntimeContractForHome(srv.cfg.Home).Marker)
	if err != nil || !exists {
		t.Fatalf("marker exists=%v err=%v", exists, err)
	}
	if mode, err := RuntimeServiceMode(marker, exists, ServiceMagpie); err != nil || mode != RuntimeModeTakeover {
		t.Fatalf("marker magpie mode=%q err=%v", mode, err)
	}
	if mode, err := RuntimeServiceMode(marker, exists, ServiceMultica); err != nil || mode != ConnectionModeInherited {
		t.Fatalf("marker multica mode=%q err=%v", mode, err)
	}
	html := pageHTML(t, srv, session)
	for _, want := range []string{"已接管", MagpieTakeoverNoScopeText, "清除并停用", "恢复继承配置"} {
		if !strings.Contains(html, want) {
			t.Errorf("takeover page missing %q", want)
		}
	}

	// Query caches a result; re-saving the same normalized target with an
	// empty key reuses the saved credential and keeps the result.
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if payload["ok"] != true {
		t.Fatalf("query after save failed: %v", payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": g.target + "/v1"})
	if payload["address_changed"] != false || payload["requires_key"] != false || payload["normalized_before"] != g.target || payload["normalized_after"] != g.target {
		t.Fatalf("same target preview = %v", payload)
	}
	if _, hasToken := payload["confirm_token"]; hasToken {
		t.Fatalf("same target preview issued token: %v", payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target + "/v1", "api_key": "",
	})
	if code != http.StatusOK {
		t.Fatalf("same target save code=%d payload=%v", code, payload)
	}
	view = decodeMagpieView(t, payload)
	if view.Query == nil || view.Query.Name != "示***" || view.QueryFailure != nil {
		t.Fatalf("same-target save cleared cached query: %+v", view)
	}
	snapshotAfterSame, _ := srv.runtime.store.Snapshot()
	if snapshotAfterSame.Connections.Magpie.Saved.CredentialVersion != 1 {
		t.Fatalf("same-target save minted new credential version: %+v", snapshotAfterSame.Connections.Magpie.Saved)
	}
	requestsBeforeAlt := len(g.requestSnapshot())

	// Changing the address requires confirmation and a new key; the old key is
	// never sent to the new target.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{"target": altTarget})
	if code != http.StatusOK || payload["address_changed"] != true || payload["requires_key"] != true ||
		payload["normalized_before"] != g.target || payload["normalized_after"] != altTarget ||
		payload["message"] != MagpieAddressChangeText {
		t.Fatalf("alt preview = code %d payload %v", code, payload)
	}
	addressToken, _ := payload["confirm_token"].(string)
	if addressToken == "" {
		t.Fatal("alt preview missing confirm token")
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": altTarget, "api_key": "", "confirm_token": addressToken,
	})
	if code != http.StatusBadRequest || !strings.Contains(payload["error"].(string), "地址已变化") {
		t.Fatalf("address change blank key = code %d payload %v", code, payload)
	}
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": altTarget, "api_key": secondKey, "confirm_token": "wrong-token",
	})
	if code != http.StatusForbidden {
		t.Fatalf("wrong confirm code = %d", code)
	}
	// The preview token was not consumed by the rejected blank-key save.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": altTarget, "api_key": secondKey, "confirm_token": addressToken,
	})
	if code != http.StatusOK {
		t.Fatalf("address change save code=%d payload=%v", code, payload)
	}
	view = decodeMagpieView(t, payload)
	if view.Target != altTarget || view.Query != nil || view.Models != nil || view.QueryFailure != nil {
		t.Fatalf("address change did not clear cache: %+v", view)
	}
	snapshotAlt, _ := srv.runtime.store.Snapshot()
	if snapshotAlt.Connections.Magpie.Saved.Target != mustTarget(t, altTarget) ||
		snapshotAlt.Connections.Magpie.Saved.CredentialVersion != 2 {
		t.Fatalf("alt saved record = %+v", snapshotAlt.Connections.Magpie.Saved)
	}
	if len(g.requestSnapshot()) != requestsBeforeAlt {
		t.Fatal("save contacted gateway")
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if payload["ok"] != true {
		t.Fatalf("query after address change failed: %v", payload)
	}
	requests := g.requestSnapshot()
	last := requests[len(requests)-1]
	if last.Path != "/alt/v1/magpie/me" || len(last.Authorization) != 1 || last.Authorization[0] != "Bearer "+secondKey {
		t.Fatalf("new target request = %+v", last)
	}
	for _, req := range requests {
		if strings.HasPrefix(req.Path, "/alt/") && (len(req.Authorization) != 1 || req.Authorization[0] != "Bearer "+secondKey) {
			t.Fatalf("old key sent to new target: %+v", req)
		}
		if !strings.HasPrefix(req.Path, "/alt/") && strings.HasPrefix(req.Path, "/v1") && req.Authorization[0] == "Bearer "+secondKey {
			t.Fatalf("new key sent to old target: %+v", req)
		}
	}
}

func TestMagpieClearRestoreConfirmationsAndTransactions(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-clear-key",
	})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, payload)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if payload["ok"] != true {
		t.Fatal("query before clear failed")
	}

	// Clear confirm message is exact; a cancelled token cannot be reused.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	if code != http.StatusOK || payload["message"] != MagpieClearImpactText {
		t.Fatalf("clear confirm = code %d payload %v", code, payload)
	}
	token := payload["confirm_token"].(string)
	code, cancelPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/confirm/cancel", map[string]any{"confirm_token": token})
	if code != http.StatusOK || cancelPayload["cancelled"] != true {
		t.Fatalf("cancel token = code %d payload %v", code, cancelPayload)
	}
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
	if code != http.StatusForbidden {
		t.Fatalf("reused cancelled clear token code = %d, want 403", code)
	}

	// Token binding includes revision: a later save invalidates it as stale.
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	staleToken := payload["confirm_token"].(string)
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-clear-key-2",
	})
	if code != http.StatusOK {
		t.Fatalf("same target key replacement code=%d", code)
	}
	code, stalePayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": staleToken})
	if code != http.StatusConflict || !strings.Contains(stalePayload["error"].(string), "已变化") {
		t.Fatalf("stale clear code=%d payload=%v", code, stalePayload)
	}

	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	token = payload["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("clear code=%d payload=%v", code, payload)
	}
	view := decodeMagpieView(t, payload)
	if view.Status.State != MagpieStateDisabled || view.Status.Label != "已停用" || view.Target != "" || view.KeyConfigured || view.Query != nil || view.Models != nil {
		t.Fatalf("disabled view = %+v", view)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Magpie.Mode != ConnectionModeDisabled || snapshot.Connections.Magpie.Saved != nil || snapshot.Connections.Magpie.Effective != nil {
		t.Fatalf("disabled state = %+v", snapshot.Connections.Magpie)
	}
	// DeleteCredentials removes every Magpie credential envelope.
	for _, envelope := range snapshot.Credentials {
		if envelope.Service == ServiceMagpie {
			t.Fatalf("magpie credential survived clear: %+v", envelope)
		}
	}
	if _, exists, err := LoadRuntimeModePending(RuntimeContractForHome(srv.cfg.Home).Pending); err != nil || exists {
		t.Fatalf("pending left behind exists=%v err=%v", exists, err)
	}
	marker, exists, _ := LoadTakeoverMarker(RuntimeContractForHome(srv.cfg.Home).Marker)
	if mode, err := RuntimeServiceMode(marker, exists, ServiceMagpie); err != nil || mode != ConnectionModeDisabled {
		t.Fatalf("marker magpie mode=%q err=%v", mode, err)
	}
	html := pageHTML(t, srv, session)
	for _, want := range []string{"已停用", "恢复继承配置"} {
		if !strings.Contains(html, want) {
			t.Errorf("disabled page missing %q", want)
		}
	}
	if strings.Contains(html, "id=\"magpie-clear\"") {
		t.Error("disabled page still rendered clear button")
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	result := decodeMagpieResultView(t, payload)
	if result.QueryFailure == nil || result.QueryFailure.Class != "已停用" {
		t.Fatalf("disabled query failure = %+v", result.QueryFailure)
	}

	// Restore confirm message is exact and returns to inherited/unconfigured.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore/confirm", map[string]any{})
	if code != http.StatusOK || payload["message"] != MagpieRestoreImpactText {
		t.Fatalf("restore confirm = code %d payload %v", code, payload)
	}
	token = payload["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("restore code=%d payload=%v", code, payload)
	}
	view = decodeMagpieView(t, payload)
	if view.Status.State != MagpieStateUnconfigured || view.Status.Label != "未配置 Magpie" {
		t.Fatalf("restored view = %+v", view.Status)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.Connections.Magpie.Mode != ConnectionModeInherited || snapshot.Connections.Magpie.Saved != nil || len(snapshot.Credentials) != 0 {
		t.Fatalf("restored state = %+v", snapshot.Connections.Magpie)
	}
	marker, exists, _ = LoadTakeoverMarker(RuntimeContractForHome(srv.cfg.Home).Marker)
	if mode, err := RuntimeServiceMode(marker, exists, ServiceMagpie); err != nil || mode != ConnectionModeInherited {
		t.Fatalf("marker after restore = %q err=%v", mode, err)
	}
}

func TestMagpieRestoreFromDisabledReturnsToEnvironmentConfig(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	key := "sk-synthetic-env-restore-key"
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
		env.cfg.Env = func(name string) string {
			switch name {
			case "MAGPIE_BASE_URL":
				return g.target
			case "MAGPIE_API_KEY":
				return key
			}
			return ""
		}
		seedStartupCodexCatalog(t, env.cfg.Home)
	})
	session, csrf := newBAPISession(t, srv)
	// Clear directly from inherited disables env management.
	_, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	token := payload["confirm_token"].(string)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("clear from inherited code=%d payload=%v", code, payload)
	}
	view := decodeMagpieView(t, payload)
	if view.Status.State != MagpieStateDisabled {
		t.Fatalf("view after clear = %+v", view.Status)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore/confirm", map[string]any{})
	token = payload["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/restore", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("restore code=%d payload=%v", code, payload)
	}
	view = decodeMagpieView(t, payload)
	if view.Status.State != MagpieStateInherited || view.Target != g.target || !view.KeyConfigured {
		t.Fatalf("restored env view = %+v", view)
	}
	_, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
	if payload["ok"] != true {
		t.Fatalf("query after restore failed: %v", payload)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		view = srv.runtime.magpiePageView()
		if view.StartupRender != nil && view.StartupRender.Status != "running" && view.StartupRender.Status != "pending" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("restore startup auto-config did not finish: %+v", view.StartupRender)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if view.StartupRender.Status != "partial" || view.StartupRender.Failure == nil || view.StartupRender.Failure.Class != "模型列表没有取到" {
		t.Fatalf("restore startup auto-config = %+v", view.StartupRender)
	}
}

func TestMagpieInheritedRejectedEnvAddressNextStepNamesEnvVar(t *testing.T) {
	const wantReason = "MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置不受影响。"
	const wantNext = "需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理访问的地址。"
	for _, raw := range []string{"https://127.0.0.1:8443", "https://[::1]:8443", "https://localhost:8443", "https://0.0.0.0:8443", "https://[::]:8443"} {
		raw := raw
		t.Run(raw, func(t *testing.T) {
			srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
				env.cfg.Env = func(name string) string {
					switch name {
					case "MAGPIE_BASE_URL":
						return raw
					case "MAGPIE_API_KEY":
						return "sk-synthetic-inherited-env-key"
					}
					return ""
				}
			})
			view := srv.runtime.magpiePageView()
			if view.Status.State != MagpieStateInherited {
				t.Fatalf("inherited env state = %+v", view.Status)
			}
			if view.Status.Reason != wantReason {
				t.Fatalf("inherited env rejection reason = %q, want %q", view.Status.Reason, wantReason)
			}
			if view.Status.NextStep != wantNext {
				t.Fatalf("inherited env rejection next step = %q, want %q", view.Status.NextStep, wantNext)
			}
			session, _ := newBAPISession(t, srv)
			html := pageHTML(t, srv, session)
			if !strings.Contains(html, wantReason) || !strings.Contains(html, wantNext) || strings.Contains(html, "核准名单") {
				t.Fatalf("inherited env page missing exact reason/next step or mentioned allowlist:\n%s", html)
			}
		})
	}
}

func TestMagpieSaveValidationRejectsBadTargetsAndKeys(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
		env.cfg.ResolveHostIP = func(host string) ([]string, error) {
			if host == "other.example" {
				return []string{"10.0.0.5"}, nil
			}
			return []string{"93.184.216.34"}, nil
		}
	})
	session, csrf := newBAPISession(t, srv)
	cases := []struct {
		name   string
		body   map[string]any
		status int
	}{
		{"missing target", map[string]any{"target": "", "api_key": "synthetic-key"}, http.StatusBadRequest},
		{"http target", map[string]any{"target": "http://magpie.test", "api_key": "synthetic-key"}, http.StatusBadRequest},
		{"unapproved target", map[string]any{"target": "https://other.example", "api_key": "synthetic-key"}, http.StatusBadRequest},
		{"missing key", map[string]any{"target": g.target}, http.StatusBadRequest},
		{"blank whitespace key", map[string]any{"target": g.target, "api_key": "   "}, http.StatusBadRequest},
		{"key with newline", map[string]any{"target": g.target, "api_key": "synthetic\nkey"}, http.StatusBadRequest},
	}
	for _, tc := range cases {
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", tc.body)
		if code != tc.status {
			t.Errorf("%s: code=%d payload=%v, want %d", tc.name, code, payload, tc.status)
		}
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if len(snapshot.Credentials) != 0 || snapshot.Connections.Magpie.Mode != ConnectionModeInherited {
		t.Fatalf("invalid saves modified state: %+v", snapshot)
	}
}
