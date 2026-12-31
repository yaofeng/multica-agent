package web

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

const magpieTestMCPDirectoryBody = `{
  "servers": [
    {"title":"网页搜索","name":"magpie-web-search","path":"/mcp/magpie/web-search"},
    {"name":"magpie-image","path":"/mcp/magpie/image"},
    {"title":"贴图识别","name":"magpie-vision","path":"/mcp/magpie/vision"}
  ],
  "signedIn": [
    {"name":"Example Docs","url":"https://external.example/private?token=SECRET_EXTERNAL_URL","path":"/mcp/proxy/example-docs"}
  ]
}`

func TestParseMagpieMCPDirectoryResponse(t *testing.T) {
	now := time.Date(2026, 12, 23, 14, 33, 0, 0, time.FixedZone("UTC+8", 8*3600))
	view, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, magpieTestMCPDirectoryBody), now)
	if failure != nil {
		t.Fatalf("parse failure = %+v", failure)
	}
	if view.At != "2026-12-23 14:33 UTC+8" || view.Status != "查询成功" {
		t.Fatalf("directory view time/status = %+v", view)
	}
	if len(view.Servers) != 3 {
		t.Fatalf("servers = %+v", view.Servers)
	}
	if view.Servers[0].Title != "网页搜索" || view.Servers[0].Name != "magpie-web-search" || view.Servers[0].Path != "/mcp/magpie/web-search" {
		t.Fatalf("server 0 = %+v", view.Servers[0])
	}
	if view.Servers[1].Title != "magpie-image" {
		t.Fatalf("server 1 title did not fall back to name: %+v", view.Servers[1])
	}
	if !view.SignedInPresent || len(view.SignedIn) != 1 {
		t.Fatalf("signedIn = present %v %+v", view.SignedInPresent, view.SignedIn)
	}
	if view.SignedIn[0].Name != "Example Docs" || view.SignedIn[0].Path != "/mcp/proxy/example-docs" {
		t.Fatalf("signedIn 0 = %+v", view.SignedIn[0])
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "external.example") || strings.Contains(string(encoded), "SECRET_EXTERNAL_URL") {
		t.Fatalf("directory view retained raw external URL: %s", encoded)
	}

	// Present empty arrays mean zero services.
	empty, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, `{"servers":[],"signedIn":[]}`), now)
	if failure != nil {
		t.Fatalf("empty parse failure = %+v", failure)
	}
	if len(empty.Servers) != 0 || !empty.SignedInPresent || len(empty.SignedIn) != 0 {
		t.Fatalf("empty view = %+v", empty)
	}

	// Partial items keep their row and leave missing fields blank for the
	// template to render as "未提供" rather than failing the whole directory.
	partial, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, `{"servers":[{}],"signedIn":[{"name":null}]}`), now)
	if failure != nil {
		t.Fatalf("partial item parse failure = %+v", failure)
	}
	if len(partial.Servers) != 1 || partial.Servers[0].Title != "" || partial.Servers[0].Name != "" || partial.Servers[0].Path != "" {
		t.Fatalf("partial servers = %+v", partial.Servers)
	}
	if !partial.SignedInPresent || len(partial.SignedIn) != 1 || partial.SignedIn[0].Name != "" || partial.SignedIn[0].Path != "" {
		t.Fatalf("partial signedIn = %+v present=%v", partial.SignedIn, partial.SignedInPresent)
	}
	partialHTML := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{
		KeyConfigured: true, Status: MagpieStatusView{State: MagpieStateTakeover, Label: "已接管"}, MCPDirectory: partial,
	})
	if strings.Count(partialHTML, "未提供") < 5 {
		t.Fatalf("partial directory did not render missing fields as 未提供:\n%s", partialHTML)
	}

	// Missing or null signedIn is reported as "未提供", not as zero services.
	for _, raw := range []string{`{"servers":[]}`, `{"servers":[],"signedIn":null}`} {
		missing, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, raw), now)
		if failure != nil {
			t.Fatalf("missing signedIn parse failure = %+v", failure)
		}
		if missing.SignedInPresent {
			t.Fatalf("raw %s marked signedIn present: %+v", raw, missing)
		}
	}

	// Unsafe paths (absolute URLs, query strings, spaces, controls) are never
	// displayed as relative gateway paths.
	unsafe, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, `{"servers":[
	  {"name":"a","path":"https://evil.example/secret?token=x"},
	  {"name":"b","path":"//evil.example/x"},
	  {"name":"c","path":"/mcp/a?token=x"},
	  {"name":"d","path":"/mcp/a#frag"},
	  {"name":"e","path":"/mcp/a b"}
	],"signedIn":[{"name":"x","path":"http://evil.example"}]}`), now)
	if failure != nil {
		t.Fatalf("unsafe path parse failure = %+v", failure)
	}
	for _, server := range unsafe.Servers {
		if server.Path != "" {
			t.Errorf("unsafe path retained: %+v", server)
		}
	}
	if unsafe.SignedIn[0].Path != "" {
		t.Errorf("unsafe signedIn path retained: %+v", unsafe.SignedIn[0])
	}

	for _, bad := range []string{
		`{}`,
		`{"servers":null}`,
		`{"servers":{}}`,
		`{"servers":[1]}`,
		`{"servers":[{"name":1}]}`,
		`{"servers":[{"title":true}]}`,
		`{"servers":[{"name":"x","path":1}]}`,
		`{"servers":[],"signedIn":{}}`,
		`{"servers":[],"signedIn":["x"]}`,
	} {
		if _, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, bad), now); failure == nil || failure.Class != FailureMCPInvalid {
			t.Errorf("parse(%s) failure = %+v, want %s", bad, failure, FailureMCPInvalid)
		}
	}
}

func TestParseMagpieMCPHubResponse(t *testing.T) {
	reported, failure := parseMagpieMCPHubResponse(decodeMagpieTestJSON(t, `{"mcp_hub":true}`))
	if failure != nil {
		t.Fatalf("hub reported failure = %+v", failure)
	}
	if !reported.Reported || reported.Entry != magpieMCPHubEntry {
		t.Fatalf("hub reported = %+v", reported)
	}
	for _, raw := range []string{`{}`, `{"mcp_hub":false}`, `{"mcp_hub":null}`} {
		view, failure := parseMagpieMCPHubResponse(decodeMagpieTestJSON(t, raw))
		if failure != nil {
			t.Fatalf("hub raw %s failure = %+v", raw, failure)
		}
		if view.Reported || view.Entry != "" {
			t.Errorf("hub raw %s view = %+v, want not reported without entry", raw, view)
		}
	}
	if _, failure := parseMagpieMCPHubResponse(decodeMagpieTestJSON(t, `{"mcp_hub":"yes"}`)); failure == nil || failure.Class != FailureMCPInvalid {
		t.Fatalf("invalid hub field failure = %+v", failure)
	}
}

func TestMagpieMCPTemplatesStates(t *testing.T) {
	now := time.Date(2026, 12, 31, 2, 11, 0, 0, time.UTC)
	directory, failure := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, magpieTestMCPDirectoryBody), now)
	if failure != nil {
		t.Fatal(failure)
	}
	hub := &MagpieMCPHubView{Reported: true, Entry: magpieMCPHubEntry}
	configured := MagpieStatusView{State: MagpieStateTakeover, Label: "已接管"}

	html := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{
		KeyConfigured: true, Status: configured, MCPDirectory: directory,
	})
	for _, want := range []string{
		"内置服务", "已登录的外部服务",
		`<th scope="col"`, "网页搜索", "magpie-web-search", "/mcp/magpie/web-search",
		"magpie-image", "/mcp/magpie/image", "Example Docs", "/mcp/proxy/example-docs",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("directory HTML missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "暂无可见服务") {
		t.Errorf("non-empty directory rendered empty copy:\n%s", html)
	}
	if strings.Contains(html, "external.example") || strings.Contains(html, "SECRET_EXTERNAL_URL") {
		t.Errorf("directory HTML leaked raw external URL:\n%s", html)
	}

	hubHTML := renderMagpieTestTemplate(t, "magpie-mcp-hub", MagpiePageView{
		KeyConfigured: true, Status: configured, MCPHub: hub,
	})
	for _, want := range []string{"Hub", "已报告", "入口", "/mcp/magpie/hub"} {
		if !strings.Contains(hubHTML, want) {
			t.Errorf("hub HTML missing %q:\n%s", want, hubHTML)
		}
	}
	if strings.Contains(hubHTML, "重试") {
		t.Errorf("reported hub rendered retry:\n%s", hubHTML)
	}

	notReported := renderMagpieTestTemplate(t, "magpie-mcp-hub", MagpiePageView{
		KeyConfigured: true, Status: configured, MCPHub: &MagpieMCPHubView{},
	})
	if !strings.Contains(notReported, "未报告") || strings.Contains(notReported, "/mcp/magpie/hub") {
		t.Errorf("unreported hub HTML = %s", notReported)
	}

	emptyDir, _ := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, `{"servers":[],"signedIn":[]}`), now)
	emptyHTML := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{
		KeyConfigured: true, Status: configured, MCPDirectory: emptyDir,
	})
	if strings.Count(emptyHTML, ">0<") < 2 || strings.Count(emptyHTML, "暂无可见服务") != 2 {
		t.Errorf("empty directory HTML missing zero counts/empty copy:\n%s", emptyHTML)
	}

	missingSignedIn, _ := parseMagpieMCPDirectoryResponse(decodeMagpieTestJSON(t, `{"servers":[]}`), now)
	missingHTML := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{
		KeyConfigured: true, Status: configured, MCPDirectory: missingSignedIn,
	})
	if !strings.Contains(missingHTML, "未提供") || strings.Contains(missingHTML, "已登录的外部服务</h3><span class=\"badge") {
		t.Errorf("missing signedIn HTML = %s", missingHTML)
	}
	if strings.Count(missingHTML, ">0<") != 1 {
		t.Errorf("missing signedIn must not render a zero count for external services:\n%s", missingHTML)
	}

	unconfigured := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{})
	if !strings.Contains(unconfigured, "配置 Magpie 连接后才能查看 MCP 服务。") {
		t.Errorf("unconfigured directory HTML = %s", unconfigured)
	}
	if strings.Contains(unconfigured, "内置服务") || strings.Contains(unconfigured, "重试") {
		t.Errorf("unconfigured directory rendered groups or retry: %s", unconfigured)
	}
	notQueried := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{KeyConfigured: true, Status: configured})
	if !strings.Contains(notQueried, "尚未查询 MCP 服务。") {
		t.Errorf("not-queried directory HTML = %s", notQueried)
	}

	failures := []struct {
		name       string
		failure    *FailureInfo
		wantText   []string
		wantTone   string
		wantRetry  bool
		wantNoZero bool
	}{
		{
			name:       "forbidden",
			failure:    &FailureInfo{Class: FailureForbidden, Reason: "当前密钥无权查看服务目录。"},
			wantText:   []string{"无权限", "当前密钥无权查看服务目录。"},
			wantTone:   "error mcp-failure",
			wantNoZero: true,
		},
		{
			name:       "unsupported",
			failure:    &FailureInfo{Class: FailureMCPUnsupported, Reason: "当前网关不支持服务目录查询。"},
			wantText:   []string{"接口不支持", "当前网关不支持服务目录查询。"},
			wantTone:   "warn mcp-failure",
			wantNoZero: true,
		},
		{
			name:       "timeout",
			failure:    &FailureInfo{Class: FailureMCPTimeout, Reason: "请稍后重试。"},
			wantText:   []string{"查询超时", "请稍后重试。", `data-magpie-retry="mcp-directory"`, `aria-label="重试服务目录查询"`},
			wantTone:   "error mcp-failure",
			wantRetry:  true,
			wantNoZero: true,
		},
		{
			name:       "invalid",
			failure:    &FailureInfo{Class: FailureMCPInvalid, Reason: "网关返回的数据格式异常。"},
			wantText:   []string{"返回数据异常", "网关返回的数据格式异常。"},
			wantTone:   "error mcp-failure",
			wantNoZero: true,
		},
	}
	for _, tc := range failures {
		html := renderMagpieTestTemplate(t, "magpie-mcp-directory", MagpiePageView{
			KeyConfigured: true, Status: configured, MCPDirectoryFailure: tc.failure,
		})
		for _, want := range tc.wantText {
			if !strings.Contains(html, want) {
				t.Errorf("%s directory HTML missing %q:\n%s", tc.name, want, html)
			}
		}
		if !strings.Contains(html, tc.wantTone) {
			t.Errorf("%s directory HTML missing tone %q:\n%s", tc.name, tc.wantTone, html)
		}
		if tc.wantRetry != strings.Contains(html, `data-magpie-retry="mcp-directory"`) {
			t.Errorf("%s retry presence = %v:\n%s", tc.name, !tc.wantRetry, html)
		}
		if strings.Contains(html, "内置服务") || strings.Contains(html, ">0<") || strings.Contains(html, "暂无可见服务") {
			t.Errorf("%s directory failure rendered empty data:\n%s", tc.name, html)
		}
	}

	hubTimeout := renderMagpieTestTemplate(t, "magpie-mcp-hub", MagpiePageView{
		KeyConfigured: true, Status: configured,
		MCPHubFailure: &FailureInfo{Class: FailureMCPTimeout, Reason: "请稍后重试。"},
	})
	for _, want := range []string{"Hub", "查询超时", "请稍后重试。", `data-magpie-retry="mcp-hub"`, `aria-label="重试 Hub 查询"`} {
		if !strings.Contains(hubTimeout, want) {
			t.Errorf("hub timeout HTML missing %q:\n%s", want, hubTimeout)
		}
	}
	if strings.Contains(hubTimeout, "/mcp/magpie/hub") {
		t.Errorf("hub timeout rendered entry:\n%s", hubTimeout)
	}

	full, err := parsePageTemplate("magpie")
	if err != nil {
		t.Fatal(err)
	}
	var buffer bytes.Buffer
	if err := full.Execute(&buffer, magpiePageData{
		View: MagpiePageView{KeyConfigured: true, Status: configured, MCPDirectory: directory, MCPHub: hub},
		CSRF: "csrf",
	}); err != nil {
		t.Fatal(err)
	}
	page := buffer.String()
	for _, want := range []string{
		`id="magpie-mcp-card"`, `id="magpie-mcp-directory"`, `id="magpie-mcp-hub"`,
		"MCP 服务", "目录查询时间 2026-12-31 02:11 UTC",
		"目录仅显示当前密钥可见的服务，未验证工具调用或客户端同步状态。",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("full page missing %q", want)
		}
	}
}

func TestMagpieMCPEndpointsPreserveIndependentResults(t *testing.T) {
	var mu sync.Mutex
	directoryStatus := http.StatusOK
	directoryBody := magpieTestMCPDirectoryBody
	hubStatus := http.StatusOK
	hubBody := `{"mcp_hub":true}`
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		dirStatus, dirBody, hStatus, hBody := directoryStatus, directoryBody, hubStatus, hubBody
		mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/v1/magpie/mcp"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(dirStatus)
			_, _ = w.Write([]byte(dirBody))
		case strings.HasSuffix(r.URL.Path, "/v1"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(hStatus)
			_, _ = w.Write([]byte(hBody))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	srv, env := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
		env.cfg.Now = func() time.Time { return time.Date(2026, 12, 31, 2, 11, 0, 0, time.UTC) }
	})
	session, csrf := newBAPISession(t, srv)
	key := "sk-synthetic-mcp-key"
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": key,
	})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, payload)
	}
	before, _ := srv.runtime.store.Snapshot()

	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/directory", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("directory code=%d payload=%v", code, payload)
	}
	view := decodeMagpieResultView(t, payload)
	if view.MCPDirectory == nil || len(view.MCPDirectory.Servers) != 3 || !view.MCPDirectory.SignedInPresent {
		t.Fatalf("directory view = %+v", view.MCPDirectory)
	}
	if view.MCPDirectory.At != "2026-12-31 02:11 UTC" || view.MCPDirectory.Status != "查询成功" {
		t.Fatalf("directory time/status = %+v", view.MCPDirectory)
	}
	if view.MCPHub != nil || view.MCPHubFailure != nil {
		t.Fatalf("directory query set hub state: %+v / %+v", view.MCPHub, view.MCPHubFailure)
	}
	if payload["query_time"] != "2026-12-31 02:11 UTC" {
		t.Errorf("query_time = %v", payload["query_time"])
	}
	dirHTML := payload["directory_html"].(string)
	for _, want := range []string{"内置服务", "网页搜索", "magpie-image", "Example Docs", "/mcp/proxy/example-docs"} {
		if !strings.Contains(dirHTML, want) {
			t.Errorf("directory HTML missing %q:\n%s", want, dirHTML)
		}
	}
	if strings.Contains(dirHTML, "external.example") || strings.Contains(dirHTML, "SECRET_EXTERNAL_URL") {
		t.Errorf("directory HTML leaked external URL:\n%s", dirHTML)
	}

	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/hub", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("hub code=%d payload=%v", code, payload)
	}
	view = decodeMagpieResultView(t, payload)
	if view.MCPHub == nil || !view.MCPHub.Reported || view.MCPHub.Entry != magpieMCPHubEntry {
		t.Fatalf("hub view = %+v", view.MCPHub)
	}
	if view.MCPDirectory == nil || len(view.MCPDirectory.Servers) != 3 {
		t.Fatalf("hub query disturbed directory: %+v", view.MCPDirectory)
	}
	hubHTML := payload["hub_html"].(string)
	for _, want := range []string{"Hub", "已报告", "/mcp/magpie/hub"} {
		if !strings.Contains(hubHTML, want) {
			t.Errorf("hub HTML missing %q:\n%s", want, hubHTML)
		}
	}
	requests := g.requestSnapshot()
	if len(requests) != 2 || requests[0].Path != "/v1/magpie/mcp" || requests[1].Path != "/v1" {
		t.Fatalf("gateway requests = %+v", requests)
	}
	for i, req := range requests {
		if len(req.Authorization) != 1 || req.Authorization[0] != "Bearer "+key {
			t.Errorf("request %d Authorization = %v", i, req.Authorization)
		}
	}
	page := pageHTML(t, srv, session)
	for _, want := range []string{"网页搜索", "Example Docs", "已报告", "/mcp/magpie/hub", `id="magpie-mcp-card"`} {
		if !strings.Contains(page, want) {
			t.Errorf("page missing %q", want)
		}
	}

	// Directory permission failure replaces only the directory and keeps Hub.
	mu.Lock()
	directoryStatus = http.StatusForbidden
	directoryBody = `{"error":"SYNTHETIC_MCP_RAW_403_BODY_SHOULD_NOT_LEAK"}`
	mu.Unlock()
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/directory", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("forbidden directory code=%d payload=%v", code, payload)
	}
	view = decodeMagpieResultView(t, payload)
	if view.MCPDirectory != nil || view.MCPDirectoryFailure == nil || view.MCPDirectoryFailure.Class != FailureForbidden {
		t.Fatalf("forbidden directory view = %+v / %+v", view.MCPDirectory, view.MCPDirectoryFailure)
	}
	if view.MCPDirectoryFailure.Reason != "当前密钥无权查看服务目录。" {
		t.Fatalf("forbidden reason = %q", view.MCPDirectoryFailure.Reason)
	}
	if view.MCPHub == nil || !view.MCPHub.Reported || view.MCPHubFailure != nil {
		t.Fatalf("directory failure disturbed hub: %+v / %+v", view.MCPHub, view.MCPHubFailure)
	}
	dirHTML = payload["directory_html"].(string)
	for _, want := range []string{"无权限", "当前密钥无权查看服务目录。"} {
		if !strings.Contains(dirHTML, want) {
			t.Errorf("forbidden directory HTML missing %q:\n%s", want, dirHTML)
		}
	}
	for _, bad := range []string{"网页搜索", "Example Docs", "SYNTHETIC_MCP_RAW_403_BODY_SHOULD_NOT_LEAK", "重试"} {
		if strings.Contains(dirHTML, bad) {
			t.Errorf("forbidden directory HTML unexpectedly contains %q:\n%s", bad, dirHTML)
		}
	}
	if !strings.Contains(payload["hub_html"].(string), "已报告") {
		t.Errorf("hub HTML lost reported state after directory failure: %s", payload["hub_html"])
	}

	// Recover directory, then fail Hub with an unsupported endpoint (404).
	mu.Lock()
	directoryStatus = http.StatusOK
	directoryBody = magpieTestMCPDirectoryBody
	hubStatus = http.StatusNotFound
	hubBody = `{"error":"SYNTHETIC_HUB_RAW_404_SHOULD_NOT_LEAK"}`
	mu.Unlock()
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/directory", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("recovered directory code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/hub", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("unsupported hub code=%d payload=%v", code, payload)
	}
	view = decodeMagpieResultView(t, payload)
	if view.MCPHub != nil || view.MCPHubFailure == nil || view.MCPHubFailure.Class != FailureMCPUnsupported {
		t.Fatalf("unsupported hub view = %+v / %+v", view.MCPHub, view.MCPHubFailure)
	}
	if view.MCPHubFailure.Reason != "当前网关不支持 Hub 查询。" {
		t.Fatalf("unsupported hub reason = %q", view.MCPHubFailure.Reason)
	}
	if view.MCPDirectory == nil || len(view.MCPDirectory.Servers) != 3 {
		t.Fatalf("hub failure disturbed directory: %+v", view.MCPDirectory)
	}
	hubHTML = payload["hub_html"].(string)
	for _, want := range []string{"接口不支持", "当前网关不支持 Hub 查询。"} {
		if !strings.Contains(hubHTML, want) {
			t.Errorf("unsupported hub HTML missing %q:\n%s", want, hubHTML)
		}
	}
	for _, bad := range []string{"/mcp/magpie/hub", "SYNTHETIC_HUB_RAW_404_SHOULD_NOT_LEAK", "重试"} {
		if strings.Contains(hubHTML, bad) {
			t.Errorf("unsupported hub HTML unexpectedly contains %q:\n%s", bad, hubHTML)
		}
	}
	if !strings.Contains(payload["directory_html"].(string), "网页搜索") {
		t.Errorf("directory HTML lost data after hub failure: %s", payload["directory_html"])
	}

	// Invalid hub response is called out as bad data and never as not-reported.
	mu.Lock()
	hubStatus = http.StatusOK
	hubBody = `{"mcp_hub":"yes"}`
	mu.Unlock()
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/hub", map[string]any{})
	if code != http.StatusOK || payload["ok"] != false {
		t.Fatalf("invalid hub code=%d payload=%v", code, payload)
	}
	view = decodeMagpieResultView(t, payload)
	if view.MCPHubFailure == nil || view.MCPHubFailure.Class != FailureMCPInvalid {
		t.Fatalf("invalid hub failure = %+v", view.MCPHubFailure)
	}
	hubHTML = payload["hub_html"].(string)
	if !strings.Contains(hubHTML, "返回数据异常") || strings.Contains(hubHTML, "未报告") {
		t.Errorf("invalid hub HTML = %s", hubHTML)
	}
	if view.MCPDirectory == nil {
		t.Fatal("invalid hub response cleared directory")
	}

	after, _ := srv.runtime.store.Snapshot()
	if after.Revision != before.Revision || !reflect.DeepEqual(after.Connections, before.Connections) {
		t.Fatalf("MCP queries changed state: before=%+v after=%+v", before, after)
	}

	// Results are memory-only.
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	session2, _ := newBAPISession(t, restarted)
	view = decodeMagpieView(t, apiJSONCallGet(t, restarted, session2, "/api/magpie"))
	if view.MCPDirectory != nil || view.MCPDirectoryFailure != nil || view.MCPHub != nil || view.MCPHubFailure != nil {
		t.Fatalf("restart retained MCP results: %+v", view)
	}
}

func TestMagpieMCPConcurrentBindingChangeRejectsStaleResult(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/magpie/mcp") || strings.HasSuffix(r.URL.Path, "/v1") {
			once.Do(func() { close(entered) })
			<-release
			if strings.HasSuffix(r.URL.Path, "/v1/magpie/mcp") {
				magpieWriteJSON(w, http.StatusOK, magpieTestMCPDirectoryBody)
				return
			}
			magpieWriteJSON(w, http.StatusOK, `{"mcp_hub":true}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	srv, _ := startMagpieBEnv(t, g, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{g.target}
	})
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": "sk-synthetic-mcp-before-change",
	})
	if code != http.StatusOK {
		t.Fatalf("save code=%d payload=%v", code, payload)
	}
	type response struct {
		code int
		body []byte
	}
	for _, path := range []string{"/api/magpie/mcp/directory", "/api/magpie/mcp/hub"} {
		entered = make(chan struct{})
		release = make(chan struct{})
		once = sync.Once{}
		done := make(chan response, 1)
		go func(path string) {
			req := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:18443"+path, bytes.NewReader([]byte(`{}`)))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", "https://127.0.0.1:18443")
			req.Header.Set("X-CSRF-Token", csrf)
			req.AddCookie(session)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			done <- response{code: rec.Code, body: append([]byte(nil), rec.Body.Bytes()...)}
		}(path)
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("%s did not reach gateway", path)
		}
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-mcp-after-change",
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
			t.Fatalf("%s request did not finish", path)
		}
		if result.code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, result.code, result.body)
		}
		var mcpPayload map[string]any
		if err := json.Unmarshal(result.body, &mcpPayload); err != nil {
			t.Fatal(err)
		}
		if mcpPayload["ok"] != false {
			t.Fatalf("stale %s reported ok: %v", path, mcpPayload)
		}
		staleView := decodeMagpieResultView(t, mcpPayload)
		if path == "/api/magpie/mcp/directory" {
			if staleView.MCPDirectory != nil || staleView.MCPDirectoryFailure == nil || staleView.MCPDirectoryFailure.Class != "连接已变化" {
				t.Fatalf("stale directory view = %+v / %+v", staleView.MCPDirectory, staleView.MCPDirectoryFailure)
			}
		} else {
			if staleView.MCPHub != nil || staleView.MCPHubFailure == nil || staleView.MCPHubFailure.Class != "连接已变化" {
				t.Fatalf("stale hub view = %+v / %+v", staleView.MCPHub, staleView.MCPHubFailure)
			}
		}
		if strings.Contains(string(result.body), "网页搜索") || strings.Contains(string(result.body), "/mcp/magpie/hub") {
			t.Fatalf("stale %s response exposed old data: %s", path, result.body)
		}
		api := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if api.MCPDirectory != nil || api.MCPDirectoryFailure != nil || api.MCPHub != nil || api.MCPHubFailure != nil {
			t.Fatalf("stale result was cached: %+v", api)
		}
	}

	// The new binding works normally and cached results clear on clear.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/mcp/directory", map[string]any{})
	if code != http.StatusOK || payload["ok"] != true {
		t.Fatalf("directory with new key failed: %v", payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("clear confirm = %d %v", code, payload)
	}
	token := payload["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("clear = %d %v", code, payload)
	}
	view := decodeMagpieView(t, payload)
	if view.MCPDirectory != nil || view.MCPDirectoryFailure != nil || view.MCPHub != nil || view.MCPHubFailure != nil {
		t.Fatalf("clear retained MCP results: %+v", view)
	}
}

func TestMagpieMCPFrontendStaticChecks(t *testing.T) {
	rawPage, err := os.ReadFile(filepath.Join("templates", "magpie.html"))
	if err != nil {
		t.Fatal(err)
	}
	page := string(rawPage)
	for _, want := range []string{
		`id="magpie-mcp-card"`, `id="magpie-mcp-directory"`, `id="magpie-mcp-hub"`,
		`id="magpie-mcp-query-time"`, `id="magpie-mcp-footnote"`,
		`data-magpie-retry="mcp-directory"`, `data-magpie-retry="mcp-hub"`,
		`aria-label="重试服务目录查询"`, `aria-label="重试 Hub 查询"`,
		`目录仅显示当前密钥可见的服务，未验证工具调用或客户端同步状态。`,
		`data-mcp-directory-status`, `data-mcp-hub-status`,
		`id="magpie-mcp-title" tabindex="-1"`,
		`id="magpie-mcp-builtin-title" tabindex="-1"`,
		`id="magpie-mcp-signedin-title" tabindex="-1"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("magpie.html missing %q", want)
		}
	}
	if strings.Contains(page, `class="mcp-name" data-label="名称"`) {
		t.Error("name cells must not render a field label in narrow layouts")
	}
	rawJS, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(rawJS)
	for _, want := range []string{
		`/api/magpie/mcp/directory`, `/api/magpie/mcp/hub`,
		`runMCP("directory"`, `runMCP("hub"`, `正在查询服务目录`, `正在查询 Hub`,
		`重试中`, `"mcp-directory"`, `"mcp-hub"`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing %q", want)
		}
	}
	rawCSS, err := os.ReadFile(filepath.Join("static", "app.css"))
	if err != nil {
		t.Fatal(err)
	}
	css := string(rawCSS)
	for _, want := range []string{"mcp-card", ".mcp-table", "@container"} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing %q", want)
		}
	}
}
