package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func syncPageHTML(t *testing.T, srv *Server, session *http.Cookie, path string) string {
	t.Helper()
	rec := performRequest(srv, http.MethodGet, path, nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d body=%s", path, rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func syncPageByPath(t *testing.T, srv *Server, session *http.Cookie, path string) string {
	t.Helper()
	rec := performRequest(srv, http.MethodGet, path, nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status = %d", path, rec.Code)
	}
	return rec.Body.String()
}

// tagFor returns the opening tag that contains id="<id>", so assertions can
// check checked/disabled/hidden state without parsing HTML.
func tagFor(t *testing.T, body, id string) string {
	t.Helper()
	marker := `id="` + id + `"`
	index := strings.Index(body, marker)
	if index < 0 {
		t.Fatalf("missing element id %q", id)
	}
	start := strings.LastIndex(body[:index], "<")
	if start < 0 {
		t.Fatalf("missing opening tag for %q", id)
	}
	end := strings.Index(body[index:], ">")
	if end < 0 {
		t.Fatalf("unterminated tag for %q", id)
	}
	return body[start : index+end+1]
}

func assertSyncTagState(t *testing.T, body, id, state string, want bool) {
	t.Helper()
	tag := tagFor(t, body, id)
	has := strings.Contains(tag, " "+state) || strings.HasSuffix(strings.TrimSpace(tag), state+">") || strings.Contains(tag, `"`+state+`"`)
	if has != want {
		t.Fatalf("%s tag state %s = %v, want %v (tag=%q)", id, state, has, want, tag)
	}
}

func TestSyncPageStaticMarkupAndScript(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	page := read(filepath.Join("templates", "sync.html"))
	for _, want := range []string{
		`id="sync-page"`, `id="sync-title-line"`, `配置同步`,
		`id="sync-step-tab-scope"`, `id="sync-step-tab-preview"`, `id="sync-step-tab-confirm"`, `id="sync-step-tab-result"`,
		`选择范围`, `预览差异`, `确认写入`, `同步结果`,
		`id="sync-source-card"`, `id="sync-source-badge"`, `id="sync-source-retry"`, `id="sync-source-auto-hint"`, `data-auto-refresh="{{if eq .View.Entry.Kind "form"}}true{{else}}false{{end}}"`,
		`id="sync-source-target"`, `id="sync-source-key"`, `id="sync-source-models"`, `id="sync-inherited-note"`,
		`id="sync-key-availability"`, `任务密钥可用性`, `data-sync-key-availability`, `data-sync-key-tool="{{.Tool}}"`, `data-sync-key-status="{{.Status}}"`,
		`服务每次启动会按环境变量重新配置 DSH 和 Codex，在这里对它们的改动会被覆盖，要保留就在 Magpie 页面保存连接。`,
		`id="sync-targets-card"`, `id="sync-target-dsh"`, `id="sync-target-codex"`, `id="sync-target-claude"`,
		`没有找到可写入的 profile`, `容器内用户配置`, `以明文写入 Key</span>`,
		`id="sync-scope-note"`, `取消选择只影响之后的同步，不会删除已经写入的配置。`,
		`id="sync-contents-card"`, `id="sync-content-models"`, `id="sync-content-mcp"`, `id="sync-default-row"`,
		`模型和网关配置`, `DSH 严格对齐网关，Codex/Claude 保留未识别归属项`, `固定 4 项，只更新地址和鉴权`, `magpie-web-search · magpie-image-gen · magpie-vision · magpie-hub`,
		`id="sync-scope-bar"`, `id="sync-scope-reason"`, `id="sync-preview-button"`, `预览差异 →`,
		`id="sync-preview-cards"`, `class="grid g2 sync-preview"`, `id="sync-preview-notice"`, `id="sync-preview-unmanaged"`, `id="sync-preview-unmanaged-text"`, `id="sync-overwrite-unmanaged"`, `完全覆盖（清理未识别归属的模型）`, `id="sync-preview-bar"`,
		`id="sync-back-scope"`, `id="sync-check-scope"`, `返回修改`, `核对写入范围 →`,
		`id="sync-step-result"`, `id="sync-result-restore-failed"`, `id="sync-result-body"`, `id="sync-result-table"`,
		`id="sync-result-overview"`, `id="sync-result-retry"`, `id="sync-result-refresh"`, `id="sync-result-scope"`,
		`返回选择范围 →`,
		`id="sync-confirm-dialog"`, `id="sync-confirm-form"`, `确认写入工具配置？`, `id="sync-confirm-range"`,
		`id="sync-confirm-files"`, `id="sync-confirm-blocked"`, `id="sync-confirm-impact"`,
		`id="sync-confirm-writing"`, `id="sync-write-steps"`, `id="sync-confirm-back" autofocus`, `id="sync-confirm-submit"`,
		`<meta name="csrf-token" content="{{.CSRF}}">`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("sync.html missing %q", want)
		}
	}
	if strings.Contains(page, "尚未开放") || strings.Contains(page, "placeholder") {
		t.Error("sync.html still references placeholder page")
	}
	if strings.Count(page, "<script") != 1 || !strings.Contains(page, `<script src="{{assetURL "app.js"}}" defer></script>`) {
		t.Error("sync.html must only load the versioned shared app.js script")
	}
	if strings.Contains(page, "style=") || strings.Contains(page, "onclick=") || strings.Contains(page, "onsubmit=") {
		t.Error("sync.html must not contain inline styles or handlers")
	}
	for _, absent := range []string{"sync-claude-consent", "sync-claude-checkbox", "我同意本次明文写入 Claude Code", "Claude Code · 仅本次授权"} {
		if strings.Contains(page, absent) {
			t.Errorf("sync.html should not contain separate Claude consent markup %q", absent)
		}
	}

	js := read(filepath.Join("static", "app.js"))
	if got := strings.Count(js, "function initSync("); got != 1 {
		t.Errorf("app.js initSync definitions = %d, want 1", got)
	}
	if got := strings.Count(js, "initSync();"); got != 1 {
		t.Errorf("app.js initSync calls = %d, want 1", got)
	}
	for _, want := range []string{
		"请至少选择一款工具。", "请至少选择一类同步内容。", "正在自动查询密钥，请稍候。",
		"正在自动刷新模型目录，请稍候或只同步 MCP。", "请选择要切换到的默认模型。",
		"密钥查询失败，请点击来源卡片的重试。", "正在自动查询密钥…", "查询失败", "刷新失败",
		"正在自动刷新模型目录…",
		"来源或文件有变化，已重新预览，请核对。",
		"确认写入工具配置？", "正在写入…", " 款工具的 ", " 个文件。不中断运行中的任务，重启工具后生效。",
		"任务密钥可用性：需重新同步。请在配置同步页重新预览并写入 DSH、Codex，回读通过后新启动的任务才会取得密钥。",
		"任务密钥可用性：不可用。请按同步结果重新同步工具配置，回读通过后新启动的任务才会取得密钥。",
		"任务密钥可用性：可用。",
		"连接中断，没有收到写入结果。请先核对工具文件，不要立即重试。",
		"将写入明文 Key：", "容器内的 MCP 文件在容器重建后会丢失。",
		"仅格式变化", "条目内容相同，只统一格式和顺序。",
		"差异行只列出前 80 项，另有 ", "项未列出；新增、更新、删除的数量是完整的。",
		"删除", "删除 ", "以下模型条目没有受管标记且不在上次同步快照中，默认会保留，不会删除：",
		"overwrite_unmanaged", "sync-overwrite-unmanaged", "已选择完全覆盖，确认后将清理以下未识别归属的模型条目：",
		"刷新结果", "结果待核实",
		"暂不能写入，本次不写。",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing sync copy %q", want)
		}
	}

	css := read(filepath.Join("static", "app.css"))
	for _, want := range []string{
		`.tag.warn{background:var(--wn-bg);color:var(--wn-t)}`,
		`.tag.conflict,.drow.conflict{background:var(--er-bg);color:var(--er-t)}`,
		`.tag.del,.drow.del{background:var(--er-bg);color:var(--er-t)}`,
		`.sync-preview > :last-child:nth-child(odd){grid-column:1 / -1}`,
		`.choice.wrap{flex-wrap:wrap;row-gap:2px}`,
		`.choice .sub{flex:1 1 100%;margin-left:26px;display:flex;flex-wrap:wrap;gap:2px 10px;font-size:12px;color:var(--tx3)}`,
		`.choice-select{`,
		`.drow .val{display:block;padding-left:3.6em}`,
		`.diff .more{margin:0}`,
		`.sync-result-table th:nth-child(1){width:11em}`,
		`.sync-result-table th:nth-child(2){width:8.5em}`,
		`.sync-result-table td:nth-child(2){white-space:nowrap}`,
		`.page .actionbar{position:sticky;bottom:0}`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing sync rule %q", want)
		}
	}
}

func TestSyncPageEntryKindsRenderWithoutForm(t *testing.T) {
	t.Run("no key", func(t *testing.T) {
		srv, _ := newTestServer(t)
		session, _ := loginSession(t, srv)
		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="no_key"`, `id="sync-entry-card"`, `data-sync-entry="no_key"`,
			`还没有配置 Magpie 密钥`, `配置 Magpie 连接后，才能把模型和 MCP 写入工具配置。`,
			`href="/magpie"`, `去配置 Magpie →`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("no-key /sync missing %q", want)
			}
		}
		for _, forbidden := range []string{`id="sync-stepper"`, `id="sync-scope-bar"`, `id="sync-confirm-dialog"`, `id="sync-preview-button"`} {
			if strings.Contains(body, forbidden) {
				t.Errorf("no-key /sync rendered form element %q", forbidden)
			}
		}
	})

	t.Run("readonly key", func(t *testing.T) {
		readonlyQuery := strings.Replace(magpieTestQueryBody, `"readOnly":false`, `"readOnly":true`, 1)
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(readonlyQuery, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/key/query", map[string]any{})
		if code != http.StatusOK || payload["ok"] != true {
			t.Fatalf("query code=%d payload=%v", code, payload)
		}
		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="readonly"`, `data-sync-entry="readonly"`, `密钥为只读`,
			`只读密钥只能查看信息和用量，不能用于同步。`, `更换密钥 →`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("readonly /sync missing %q", want)
			}
		}
		if strings.Contains(body, `id="sync-stepper"`) || strings.Contains(body, `id="sync-confirm-dialog"`) {
			t.Error("readonly /sync rendered a form")
		}
		if magpieGoSyncFromView(decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))) {
			t.Error("readonly view still offered 去同步")
		}
		if strings.Contains(syncPageByPath(t, srv, session, "/magpie"), "去同步") ||
			strings.Contains(syncPageByPath(t, srv, session, "/"), "去同步") {
			t.Error("readonly page rendered 去同步 entry")
		}
	})

	t.Run("disabled", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": syncTestKey,
		})
		if code != http.StatusOK {
			t.Fatalf("save code=%d payload=%v", code, payload)
		}
		_, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear/confirm", map[string]any{})
		clearToken, _ := confirm["confirm_token"].(string)
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/clear", map[string]any{"confirm_token": clearToken})
		if code != http.StatusOK {
			t.Fatalf("clear code=%d payload=%v", code, payload)
		}
		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="disabled"`, `data-sync-entry="disabled"`, `Magpie 已停用`,
			`恢复继承配置后才能同步。`, `去 Magpie →`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("disabled /sync missing %q", want)
			}
		}
		if strings.Contains(body, `id="sync-stepper"`) || strings.Contains(body, `id="sync-confirm-dialog"`) {
			t.Error("disabled /sync rendered a form")
		}
		if strings.Contains(syncPageByPath(t, srv, session, "/magpie"), "去同步") ||
			strings.Contains(syncPageByPath(t, srv, session, "/"), "去同步") {
			t.Error("disabled page rendered 去同步 entry")
		}
	})

	t.Run("runtime lock busy", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, _ := newBAPISession(t, srv)
		if !strings.Contains(syncPageByPath(t, srv, session, "/magpie"), "去同步") {
			t.Fatal("configured inherited page should offer 去同步 before the lock is held")
		}
		srv.runtime.lockErr = ErrRuntimeLockBusy
		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="page_readonly"`, `data-sync-entry="page_readonly"`,
			`另一个入口持有运行锁`, `当前页面只读，不会写入工具配置。请等待另一个入口结束后重启服务。`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("lock-busy /sync missing %q", want)
			}
		}
		if strings.Contains(body, `id="sync-stepper"`) || strings.Contains(body, `id="sync-confirm-dialog"`) {
			t.Error("lock-busy /sync rendered a form")
		}
		if strings.Contains(syncPageByPath(t, srv, session, "/magpie"), "去同步") ||
			strings.Contains(syncPageByPath(t, srv, session, "/"), "去同步") {
			t.Error("locked page still rendered 去同步 entry")
		}
	})

	t.Run("inherited loopback address", func(t *testing.T) {
		const (
			wantReason = "MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置不受影响。"
			wantNext   = "需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理访问的地址。"
		)
		srv, _ := startMagpieBEnv(t, nil, func(env *testEnv) {
			env.cfg.Env = func(name string) string {
				switch name {
				case "MAGPIE_BASE_URL":
					return "https://127.0.0.1:8443"
				case "MAGPIE_API_KEY":
					return "sk-synthetic-inherited-env-key"
				}
				return ""
			}
		})
		session, _ := newBAPISession(t, srv)
		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="address_invalid"`, `data-sync-entry="address_invalid"`,
			wantReason, `下一步：` + wantNext,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("invalid-address /sync missing %q", want)
			}
		}
		if strings.Contains(body, `id="sync-stepper"`) || strings.Contains(body, `id="sync-confirm-dialog"`) {
			t.Error("invalid-address /sync rendered a form")
		}
	})

	t.Run("dsh profiles unavailable disables the row", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, env := startSyncTestEnv(t, g, nil)
		dshPath := filepath.Join(env.cfg.Home, ".dsh")
		if err := os.RemoveAll(dshPath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(t.TempDir(), dshPath); err != nil {
			t.Fatal(err)
		}
		session, _ := newBAPISession(t, srv)
		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="form"`, `data-dsh-profiles-available="false"`, `没有找到可写入的 profile`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("no-profile /sync missing %q", want)
			}
		}
		if !strings.Contains(tagFor(t, body, "sync-target-dsh"), "disabled") {
			t.Error("DSH row should be disabled without a writable profile")
		}
	})
}

func magpieGoSyncFromView(view MagpiePageView) bool {
	return view.GoSync
}

func TestSyncScopePageFlowAndResultStates(t *testing.T) {
	t.Run("first entry no preselect, confirm MCP-only scope, result page and overview", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)

		body := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-entry-kind="form"`, `id="sync-stepper"`, `id="sync-source-card"`,
			`尚未同步`, `尚未查询`, `尚未刷新`, `服务每次启动会按环境变量重新配置 DSH 和 Codex`,
			`profile：<code>multica</code>`, `请至少选择一款工具。`,
			`<span id="sync-scope-reason">请至少选择一款工具。</span>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("first /sync missing %q", want)
			}
		}
		if strings.Contains(body, " checked") {
			t.Error("first entry must not preselect any target, content or default model")
		}
		if strings.Contains(body, " selected") {
			t.Error("first entry must not preselect a default model option")
		}
		if !strings.Contains(tagFor(t, body, "sync-scope-note"), "hidden") {
			t.Error("first entry must hide the post-confirm scope note")
		}
		if !strings.Contains(tagFor(t, body, "sync-preview-button"), "disabled") {
			t.Error("preview button should start disabled without a selection")
		}
		if strings.Contains(tagFor(t, body, "sync-default-row"), "hidden") {
			t.Error("first entry should show the default model row")
		}
		if !strings.Contains(tagFor(t, body, "sync-default-model"), "disabled") {
			t.Error("default model select should be disabled while the toggle is unchecked")
		}

		magpieView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if magpieView.Status.State != MagpieStateInherited || !magpieView.GoSync {
			t.Fatalf("configured inherited view = status %+v go_sync=%v", magpieView.Status, magpieView.GoSync)
		}
		magpiePage := syncPageByPath(t, srv, session, "/magpie")
		if !strings.Contains(magpiePage, `id="magpie-go-sync"`) || !strings.Contains(magpiePage, `href="/harness/sync"`) {
			t.Error("Magpie page should offer 去同步 before the scope is confirmed")
		}
		overviewPage := syncPageByPath(t, srv, session, "/")
		if !strings.Contains(overviewPage, `id="overview-go-sync"`) || !strings.Contains(overviewPage, `href="/harness/sync"`) {
			t.Error("overview Magpie card should offer 去同步 before the scope is confirmed")
		}
		if !strings.Contains(overviewPage, `data-sync-tile`) || !strings.Contains(overviewPage, `尚未同步`) ||
			!strings.Contains(overviewPage, `暂无记录 · 未选择工具`) {
			t.Error("overview should render the empty real sync tile before the first sync")
		}
		if strings.Contains(body, syncTestKey) || strings.Contains(magpiePage, syncTestKey) || strings.Contains(overviewPage, syncTestKey) {
			t.Fatal("sync pages leaked the API key")
		}

		syncQueryAndRefresh(t, srv, session, csrf)
		body = syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`可调用 · `, ` 查询`, `1 个模型 · `, ` 更新`,
			`<span id="sync-scope-reason">请至少选择一款工具。</span>`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("queried /sync missing %q", want)
			}
		}
		if strings.Contains(body, syncTestKey) {
			t.Fatal("queried /sync leaked the API key")
		}

		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex"}, []string{"mcp"}, "", ""))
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
		if op["status"] != "done" {
			t.Fatalf("operation = %v", op)
		}

		body = syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-scope-confirmed="true"`, `2 款已写入`, `上次同步 `,
			`取消选择只影响之后的同步，不会删除已经写入的配置。`,
			`已写入`,
			`回读通过 · 配置已写入。任务密钥不可用。原因：DSH 模型配置缺失。请重新同步工具配置。运行中的任务没有中断，重启 DSH 后生效。`,
			`回读通过 · 配置已写入。任务密钥不可用。原因：Codex 模型地址与当前网关不一致。请重新同步工具配置。运行中的任务没有中断，重启 Codex 后生效。`,
			`DSH 已写入；Codex 已写入`,
			`id="sync-key-availability"`, `任务密钥可用性`,
			`data-sync-key-tool="dsh" data-sync-key-status="blocked"`,
			`data-sync-key-tool="codex" data-sync-key-status="blocked"`,
			`DSH 模型配置缺失`, `Codex 模型地址与当前网关不一致`,
		} {
			if !strings.Contains(body, want) {
				t.Errorf("confirmed /sync missing %q", want)
			}
		}
		if strings.Contains(body, `data-sync-pending`) {
			t.Error("confirmed /sync should not show 待同步 before the connection changes")
		}
		if !strings.Contains(tagFor(t, body, "sync-target-dsh"), "checked") ||
			!strings.Contains(tagFor(t, body, "sync-target-codex"), "checked") {
			t.Error("confirmed scope should preselect DSH and Codex")
		}
		if strings.Contains(tagFor(t, body, "sync-target-claude"), "checked") {
			t.Error("confirmed scope should leave unselected Claude unchecked")
		}
		if !strings.Contains(tagFor(t, body, "sync-content-mcp"), "checked") ||
			strings.Contains(tagFor(t, body, "sync-content-models"), "checked") {
			t.Error("confirmed scope should preselect MCP only")
		}
		if strings.Contains(tagFor(t, body, "sync-change-default"), "checked") ||
			!strings.Contains(tagFor(t, body, "sync-default-model"), "disabled") {
			t.Error("confirmed MCP-only scope should leave the default model toggle off")
		}
		if !strings.Contains(tagFor(t, body, "sync-default-row"), "hidden") {
			t.Error("MCP-only scope should hide the default model row")
		}
		if strings.Contains(tagFor(t, body, "sync-scope-note"), "hidden") {
			t.Error("confirmed scope should show the scope note")
		}
		if got := tagFor(t, body, "sync-preview-button"); strings.Contains(got, "disabled") {
			t.Error("confirmed scope with query ready should enable preview")
		}
		if strings.Contains(body, syncTestKey) {
			t.Fatal("settled /sync leaked the API key")
		}

		resultPage := syncPageHTML(t, srv, session, "/harness/sync?result=1")
		for _, want := range []string{
			`data-step="result"`, `同步结果`, `id="sync-result-table"`, `DSH`, `Codex`, `已写入`,
			`回读通过 · 配置已写入。任务密钥不可用。原因：DSH 模型配置缺失。`,
			`任务密钥可用性：不可用。DSH 模型配置缺失。请重新同步工具配置。`,
			`href="/"`, `返回概览`, `返回选择范围 →`,
		} {
			if !strings.Contains(resultPage, want) {
				t.Errorf("result page missing %q", want)
			}
		}
		if !strings.Contains(tagFor(t, resultPage, "sync-step-scope"), "hidden") {
			t.Error("result page should hide the scope panel")
		}
		if strings.Contains(tagFor(t, resultPage, "sync-step-result"), "hidden") {
			t.Error("result page should show the result panel")
		}
		if !strings.Contains(tagFor(t, resultPage, "sync-result-retry"), "hidden") {
			t.Error("no retry button should show for a clean written result")
		}
		if !strings.Contains(tagFor(t, resultPage, "sync-result-refresh"), "hidden") {
			t.Error("refresh result should stay hidden for a settled result")
		}

		if got := syncPageByPath(t, srv, session, "/magpie"); strings.Contains(got, "去同步") || strings.Contains(got, MagpieTakeoverNoScopeText) {
			t.Error("confirmed scope should remove 去同步 and NoSyncScopeText from the Magpie page")
		}
		if got := syncPageByPath(t, srv, session, "/"); strings.Contains(got, "去同步") {
			t.Error("confirmed scope should remove 去同步 from the overview Magpie card")
		}
		apiView := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if apiView.GoSync || apiView.NoSyncScopeText != "" {
			t.Fatalf("confirmed Magpie API view go_sync=%v no_scope=%q", apiView.GoSync, apiView.NoSyncScopeText)
		}
		var overview Overview
		raw, err := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &overview); err != nil {
			t.Fatal(err)
		}
		if overview.Sync == nil || overview.Sync.Label != "2 款已写入" || overview.Sync.Tone != "ok" ||
			overview.Sync.LastStatus != SyncStatusWritten || overview.Sync.ShowResultLink ||
			!strings.Contains(overview.Sync.Detail, "DSH、Codex") {
			t.Fatalf("overview sync tile after written sync = %+v", overview.Sync)
		}
		if overview.Magpie == nil || overview.Magpie.GoSync || overview.Magpie.NoSyncScopeText != "" {
			t.Fatalf("overview Magpie after confirm = %+v", overview.Magpie)
		}
		// The page must not expose the configured key anywhere.
		for _, path := range []string{"/", "/harness/sync", "/harness/sync?result=1", "/magpie", "/api/overview", "/api/magpie", "/api/sync"} {
			rec := performRequest(srv, http.MethodGet, path, nil, nil, session)
			if strings.Contains(rec.Body.String(), syncTestKey) {
				t.Fatalf("%s leaked the API key", path)
			}
		}
		if view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync")); view.LastSync == nil ||
			view.LastSync.WrittenCount != 2 || len(view.LastSync.Items) != 2 ||
			!syncScopeConfirmedState(mustSyncState(t, srv).Sync) {
			t.Fatalf("sync API view after write = %+v", view)
		}
	})

	t.Run("confirmed default model preselected and preview enabled", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, nil)
		session, csrf := newBAPISession(t, srv)
		syncQueryAndRefresh(t, srv, session, csrf)
		code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"models"}, "demo/base", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
			"confirm_token": decodeSyncPreview(t, payload).ConfirmToken,
		})
		if code != http.StatusOK {
			t.Fatalf("apply code=%d payload=%v", code, payload)
		}
		waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
		body := syncPageHTML(t, srv, session, "/harness/sync")
		if !strings.Contains(tagFor(t, body, "sync-target-dsh"), "checked") ||
			strings.Contains(tagFor(t, body, "sync-target-codex"), "checked") {
			t.Error("target preselection should follow the confirmed scope")
		}
		if !strings.Contains(tagFor(t, body, "sync-content-models"), "checked") ||
			strings.Contains(tagFor(t, body, "sync-content-mcp"), "checked") {
			t.Error("content preselection should follow the confirmed scope")
		}
		if !strings.Contains(tagFor(t, body, "sync-change-default"), "checked") ||
			strings.Contains(tagFor(t, body, "sync-default-model"), "disabled") {
			t.Error("default model toggle should be restored from the confirmed scope")
		}
		if strings.Contains(tagFor(t, body, "sync-default-row"), "hidden") {
			t.Error("models scope should show the default model row")
		}
		if !strings.Contains(body, `<option value="demo/base" selected>demo/base · 基础模型</option>`) {
			t.Error("default model select should mark the confirmed model as selected")
		}
		if strings.Contains(body, `请选择要切换到的默认模型。`) {
			t.Error("confirmed default model should satisfy the preview reason check")
		}
		if strings.Contains(tagFor(t, body, "sync-preview-button"), "disabled") {
			t.Error("confirmed scope with models snapshot and default model should enable preview")
		}
		if !strings.Contains(body, "1 款已写入") {
			t.Error("header should report the written tool count")
		}
	})

	t.Run("takeover overview tile, written result page and pending sync", func(t *testing.T) {
		g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
		srv, _ := startSyncTestEnv(t, g, func(env *testEnv) {
			env.cfg.AllowedTargets = []string{g.target, "https://other.example"}
		})
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": syncTestKey,
		})
		if code != http.StatusOK {
			t.Fatalf("save code=%d payload=%v", code, payload)
		}
		syncQueryAndRefresh(t, srv, session, csrf)

		before := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if before.Status.State != MagpieStateTakeover || !before.GoSync || before.NoSyncScopeText != MagpieTakeoverNoScopeText {
			t.Fatalf("takeover Magpie view before sync = status %+v go_sync=%v text=%q", before.Status, before.GoSync, before.NoSyncScopeText)
		}
		magpiePage := syncPageByPath(t, srv, session, "/magpie")
		if !strings.Contains(magpiePage, `id="magpie-go-sync"`) || !strings.Contains(magpiePage, MagpieTakeoverNoScopeText) {
			t.Error("takeover Magpie page should show 去同步 and the no-scope text before confirming")
		}
		overviewPage := syncPageByPath(t, srv, session, "/")
		if !strings.Contains(overviewPage, `id="overview-go-sync"`) || !strings.Contains(overviewPage, MagpieTakeoverNoScopeText) {
			t.Error("takeover overview Magpie card should show 去同步 and the no-scope text before confirming")
		}

		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"mcp"}, "", ""))
		if code != http.StatusOK {
			t.Fatalf("preview code=%d payload=%v", code, payload)
		}
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{
			"confirm_token": decodeSyncPreview(t, payload).ConfirmToken,
		})
		if code != http.StatusOK {
			t.Fatalf("apply code=%d payload=%v", code, payload)
		}
		waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))

		var overview Overview
		raw, err := json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, &overview); err != nil {
			t.Fatal(err)
		}
		if overview.Sync == nil || overview.Sync.Label != "3 款已写入" || overview.Sync.Tone != "ok" ||
			overview.Sync.LastStatus != SyncStatusWritten || overview.Sync.ShowResultLink ||
			!strings.Contains(overview.Sync.Detail, "DSH、Codex、Claude Code") {
			t.Fatalf("written overview tile = %+v", overview.Sync)
		}
		if overview.Magpie == nil || overview.Magpie.GoSync || overview.Magpie.NoSyncScopeText != "" {
			t.Fatalf("overview Magpie after confirm = %+v", overview.Magpie)
		}
		overviewPage = syncPageByPath(t, srv, session, "/")
		for _, want := range []string{
			`data-sync-tile`, `data-sync-status="written"`, `class="led ok"`, `<strong>3 款已写入</strong>`,
			`DSH、Codex、Claude Code`,
		} {
			if !strings.Contains(overviewPage, want) {
				t.Errorf("overview page after written sync missing %q", want)
			}
		}
		if strings.Contains(overviewPage, `data-sync-pending="true"`) || strings.Contains(overviewPage, "去同步") {
			t.Error("settled overview rendered pending marker or 去同步")
		}
		magpiePage = syncPageByPath(t, srv, session, "/magpie")
		if strings.Contains(magpiePage, "去同步") || strings.Contains(magpiePage, MagpieTakeoverNoScopeText) {
			t.Error("confirmed takeover Magpie page still rendered 去同步 or no-scope text")
		}
		apiMagpie := decodeMagpieView(t, apiJSONCallGet(t, srv, session, "/api/magpie"))
		if apiMagpie.GoSync || apiMagpie.NoSyncScopeText != "" {
			t.Fatalf("confirmed takeover Magpie API go_sync=%v no_scope=%q", apiMagpie.GoSync, apiMagpie.NoSyncScopeText)
		}

		resultPage := syncPageHTML(t, srv, session, "/harness/sync?result=1")
		for _, want := range []string{
			`data-step="result"`, `DSH`, `Codex`, `Claude Code`, `已写入`,
			`已写入明文 Key`, `data-sync-result-tool="claude"`,
		} {
			if !strings.Contains(resultPage, want) {
				t.Errorf("written result page missing %q", want)
			}
		}
		if !strings.Contains(tagFor(t, resultPage, "sync-result-retry"), "hidden") {
			t.Error("written result without recovered tools should hide the retry button")
		}

		// Same-target key rotation preserves the confirmed scope: no pending
		// marker and the last partial result stays as reported.
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": g.target, "api_key": "sk-synthetic-second-takeover-key",
		})
		if code != http.StatusOK {
			t.Fatalf("second save code=%d payload=%v", code, payload)
		}
		raw, err = json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview"))
		if err != nil {
			t.Fatal(err)
		}
		overview = Overview{}
		if err := json.Unmarshal(raw, &overview); err != nil {
			t.Fatal(err)
		}
		if overview.Sync == nil || overview.Sync.Label != "3 款已写入" || overview.Sync.Tone != "ok" ||
			overview.Sync.PendingSync || overview.Sync.LastStatus != SyncStatusWritten ||
			!strings.Contains(overview.Sync.Detail, "DSH、Codex、Claude Code") {
			t.Fatalf("rotated overview tile = %+v", overview.Sync)
		}
		if strings.Contains(syncPageByPath(t, srv, session, "/"), `data-sync-pending="true"`) {
			t.Error("same-target rotation marked overview pending")
		}

		// A gateway change invalidates the confirmed scope and marks it pending.
		code, previewPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/preview", map[string]any{
			"target": "https://other.example",
		})
		if code != http.StatusOK {
			t.Fatalf("target change preview code=%d payload=%v", code, previewPayload)
		}
		addressToken, _ := previewPayload["confirm_token"].(string)
		code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
			"target": "https://other.example", "api_key": "sk-synthetic-third-takeover-key", "confirm_token": addressToken,
		})
		if code != http.StatusOK {
			t.Fatalf("third save code=%d payload=%v", code, payload)
		}
		raw, err = json.Marshal(apiJSONCallGet(t, srv, session, "/api/overview"))
		if err != nil {
			t.Fatal(err)
		}
		overview = Overview{}
		if err := json.Unmarshal(raw, &overview); err != nil {
			t.Fatal(err)
		}
		if overview.Sync == nil || overview.Sync.Label != "待同步" || overview.Sync.Tone != "warn" ||
			!overview.Sync.PendingSync || overview.Sync.LastStatus != SyncStatusWritten ||
			!strings.Contains(overview.Sync.Detail, "DSH、Codex、Claude Code") {
			t.Fatalf("pending overview tile = %+v", overview.Sync)
		}
		overviewPage = syncPageByPath(t, srv, session, "/")
		for _, want := range []string{
			`data-sync-pending="true"`, `data-sync-status="written"`, `class="led warn"`, `<strong>待同步</strong>`,
			`DSH、Codex、Claude Code`,
		} {
			if !strings.Contains(overviewPage, want) {
				t.Errorf("pending overview page missing %q", want)
			}
		}
		syncPage := syncPageHTML(t, srv, session, "/harness/sync")
		for _, want := range []string{
			`data-pending-sync="true"`, `data-sync-pending`, `<strong>待同步</strong>`,
			`上次同步 `, `3 款已写入`,
			`data-sync-key-tool="dsh" data-sync-key-status="verification_required"`,
			`data-sync-key-tool="codex" data-sync-key-status="verification_required"`,
		} {
			if !strings.Contains(syncPage, want) {
				t.Errorf("pending /sync page missing %q", want)
			}
		}
		if strings.Contains(syncPage, `data-pending-sync="true"`) {
			lastLineStart := strings.Index(syncPage, `id="sync-title-line"`)
			lastLineEnd := strings.Index(syncPage[lastLineStart:], `</p>`)
			titleLine := syncPage[lastLineStart : lastLineStart+lastLineEnd]
			if strings.Contains(titleLine, `· 待同步`) {
				t.Errorf("pending sync replaced the last-sync result label in the title line: %q", titleLine)
			}
		}
	})
}

func TestSyncResultTemplateStates(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	base := SyncPageView{
		Entry:          SyncEntryView{Kind: "form", Ready: true},
		Source:         SyncSourceView{Mode: ConnectionModeInherited, Target: "https://magpie.example", KeyConfigured: true, QueryReady: true, ModelsReady: true},
		ScopeConfirmed: true,
		ConfirmedScope: &SyncScopeView{Targets: []string{"dsh", "codex"}, Contents: []string{"mcp"}},
	}
	t.Run("restore failed result", func(t *testing.T) {
		view := base
		path := "/home/ubuntu/.dsh/profiles/multica/cordis.patch.yml"
		view.LastSync = &SyncResultView{
			At: "2026-12-23T08:20:00Z", Status: SyncStatusPartial,
			RestoreFailedFiles: []string{path}, RestoreFailed: true,
			Items: []SyncItemResult{
				{Tool: "dsh", Result: SyncResultRestoreFailed, Reason: "readback mismatch", RestoreFailedFiles: []string{path}},
				{Tool: "codex", Result: SyncResultWritten, KeyStatus: "available"},
			},
		}
		out := executeTestPage(t, "sync", syncPageData{View: view, Now: now, OpenResult: true})
		for _, want := range []string{
			path, `修复之前不要重试同步。`, `DSH 的原文件没能恢复：` + path,
			`恢复失败`, `badge err`, `只选 DSH 重新预览`,
			`DSH 恢复失败；Codex 已写入`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("restore-failed result missing %q", want)
			}
		}
		if strings.Contains(tagFor(t, out, "sync-result-restore-failed"), "hidden") {
			t.Error("restore-failed box should be visible")
		}
		if strings.Contains(tagFor(t, out, "sync-result-retry"), "hidden") {
			t.Error("retry button should be visible for a recovered/restore-failed tool")
		}
		if !strings.Contains(tagFor(t, out, "sync-result-bar"), `data-result-retry-tool="dsh"`) {
			t.Error("result bar should target DSH for retry")
		}
	})

	t.Run("pending result and refresh", func(t *testing.T) {
		view := base
		view.PendingSync = true
		view.LastSync = &SyncResultView{
			At: "2026-12-23T08:20:00Z", Status: SyncResultPending, Pending: true,
			Targets: []string{"dsh"}, Items: []SyncItemResult{{Tool: "dsh", Result: SyncResultPending}},
		}
		out := executeTestPage(t, "sync", syncPageData{View: view, Now: now, OpenResult: true})
		for _, want := range []string{
			`data-sync-pending`, `<strong>待同步</strong>`,
			`结果待核实`, `连接中断，没有收到写入结果。请先核对工具文件，不要立即重试。`,
			`刷新结果`, `badge warn`, `data-result-pending="true"`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("pending result missing %q", want)
			}
		}
		if strings.Contains(tagFor(t, out, "sync-result-refresh"), "hidden") {
			t.Error("refresh result button should be visible while pending")
		}
		if !strings.HasPrefix(view.ResultSummaryText(), "上次同步 12-23 ") && !strings.Contains(view.ResultSummaryText(), "结果待核实") {
			t.Errorf("pending summary text = %q", view.ResultSummaryText())
		}
		if strings.Contains(view.ResultSummaryText(), "T08:20") {
			t.Errorf("pending summary exposed raw RFC3339 time: %q", view.ResultSummaryText())
		}
	})

	t.Run("unwritten recovered skipped blocked and key hints", func(t *testing.T) {
		view := base
		view.LastSync = &SyncResultView{
			At: "2026-12-23T08:20:00Z", Status: SyncStatusPartial,
			Items: []SyncItemResult{
				{Tool: "dsh", Result: SyncResultUnwritten, Reason: "mkdir: permission denied"},
				{Tool: "codex", Result: SyncResultRecovered, Reason: "readback mismatch", KeyStatus: "available"},
				{Tool: "claude", Result: SyncResultSkipped},
			},
		}
		out := executeTestPage(t, "sync", syncPageData{View: view, Now: now, OpenResult: true})
		for _, want := range []string{
			`目录不可写（permission denied）。文件没有改动。`, `下一步`,
			`请检查目录权限、磁盘空间或文件占用情况后重试。`,
			`未写入`, `已恢复原文件`, `写入中途失败，已改动的原文件已恢复。原因：回读不一致。`,
			`请检查目录权限、磁盘空间或文件占用情况后重试。`,
			`暂不能写入，文件没有改动。`, `已跳过`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("result states missing %q", want)
			}
		}
		if strings.Contains(tagFor(t, out, "sync-result-retry"), "hidden") {
			t.Error("recovered tool should offer retry")
		}

		hintView := base
		hintView.LastSync = &SyncResultView{
			At: "2026-12-23T08:20:00Z", Status: SyncStatusWritten, WrittenCount: 2,
			Items: []SyncItemResult{
				{Tool: "dsh", Result: SyncResultWritten, KeyStatus: ToolKeyStatusBlocked, KeyDetail: "DSH 模型地址与当前网关不一致"},
				{Tool: "codex", Result: SyncResultWritten, KeyStatus: ToolKeyStatusVerificationRequired},
			},
		}
		out = executeTestPage(t, "sync", syncPageData{View: hintView, Now: now, OpenResult: true})
		for _, want := range []string{
			`回读通过 · 配置已写入。任务密钥不可用。原因：DSH 模型地址与当前网关不一致。请重新同步工具配置。运行中的任务没有中断，重启 DSH 后生效。`,
			`回读通过 · 配置已写入。任务密钥不可用。请重新同步工具配置。运行中的任务没有中断，重启 Codex 后生效。`,
			`任务密钥可用性：不可用。DSH 模型地址与当前网关不一致。请重新同步工具配置。`,
			`任务密钥可用性：需重新同步。请在配置同步页重新预览并写入 DSH、Codex，回读通过后新启动的任务才会取得密钥。`,
		} {
			if !strings.Contains(out, want) {
				t.Errorf("key hint result missing %q", want)
			}
		}
		legacy := SyncResultKeyHint(SyncItemResult{Tool: "dsh", Result: SyncResultWritten, KeyStatus: "missing"})
		if !strings.Contains(legacy, "任务密钥可用性：不可用") || strings.Contains(legacy, "容器环境变量") {
			t.Errorf("legacy key hint = %q", legacy)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "claude", Result: SyncResultWritten, KeyStatus: "available", Files: []string{"/home/ubuntu/.claude/settings.json"}}); strings.Contains(got, "容器内的 MCP 文件在容器重建后会丢失。") || !strings.Contains(got, "~/.claude/settings.json") || !strings.Contains(got, "回读通过 · 生效未验证。") || !strings.Contains(got, "已写入明文 Key：~/.claude/settings.json。") || strings.Contains(got, "新进程可取得 Key") {
			t.Errorf("claude written description = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "claude", Result: SyncResultWritten, KeyStatus: "available", Files: []string{"/home/ubuntu/.claude/settings.json", "/home/ubuntu/.claude.json"}}); !strings.Contains(got, "容器内的 MCP 文件在容器重建后会丢失。") || !strings.Contains(got, "已写入明文 Key：~/.claude/settings.json、~/.claude.json。") || strings.Contains(got, "新进程可取得 Key") || !strings.Contains(got, "生效未验证。运行") {
			t.Errorf("claude written description with config = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "claude", Result: SyncResultBlocked, Reason: "无法解析"}); !strings.Contains(got, "暂不能写入，文件没有改动。原因：无法解析。") {
			t.Errorf("blocked description = %q", got)
		}
		if got := SyncResultNextStep(SyncItemResult{Tool: "codex", Result: SyncResultBlocked}); got != "修正后重新预览，或取消选择 Codex。" {
			t.Errorf("blocked next step = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "codex", Result: SyncResultBlocked, Class: "parse", Reason: "cannot parse /home/ubuntu/.codex/config.toml: array is incomplete"}); !strings.Contains(got, "~/.codex/config.toml 无法解析（array is incomplete）") || strings.Contains(got, "/home/ubuntu") {
			t.Errorf("blocked raw reason description = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "dsh", Result: SyncResultUnwritten, Class: "unwritable", Reason: "mkdir /home/ubuntu/.dsh/profiles: permission denied"}); !strings.Contains(got, "~/.dsh/profiles 目录不可写（permission denied）") || strings.Contains(got, "/home/ubuntu") {
			t.Errorf("unwritten raw reason description = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "codex", Result: SyncResultRestoreFailed, Reason: "readback failed for /home/ubuntu/.codex/config.toml: readback hash mismatch"}); !strings.Contains(got, "~/.codex/config.toml 回读失败（readback hash mismatch）") || strings.Contains(got, "/home/ubuntu") {
			t.Errorf("restore failed raw reason description = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "dsh", Result: SyncResultUnchanged, KeyStatus: ToolKeyStatusAvailable}); got != "配置已写入；内容已是最新，文件没有改动。任务密钥可用。" {
			t.Errorf("unchanged description = %q", got)
		}
		if got := SyncResultRowDescription(SyncItemResult{Tool: "dsh", Result: SyncResultUnchanged}); !strings.Contains(got, "任务密钥不可用") || !strings.Contains(got, "请重新同步工具配置") {
			t.Errorf("unchanged unavailable description = %q", got)
		}
		if got := SyncResultBadgeClass(SyncResultWritten); got != "ok" {
			t.Errorf("written badge class = %q", got)
		}
		if got := SyncResultBadgeClass(SyncResultRecovered); got != "warn" {
			t.Errorf("recovered badge class = %q", got)
		}
		if got := SyncResultBadgeClass(SyncResultBlocked); got != "warn" {
			t.Errorf("blocked badge class = %q", got)
		}
		if got := SyncResultBadgeClass(SyncResultRestoreFailed); got != "err" {
			t.Errorf("restore failed badge class = %q", got)
		}
		if got := SyncResultBadgeClass(SyncResultSkipped); got != "" {
			t.Errorf("skipped badge class = %q", got)
		}
	})
}

func TestSyncResultReasonSkippingClassificationAndPathlessDetail(t *testing.T) {
	t.Run("skipping path refusal uses structured class", func(t *testing.T) {
		got := SyncResultRowDescription(SyncItemResult{
			Tool: "codex", Result: SyncResultBlocked, Class: "path",
			Reason: "skipping Codex configuration /home/ubuntu/.codex/config.toml: is a symlink",
		})
		for _, want := range []string{
			"~/.codex/config.toml 路径不在允许的目录内（is a symlink）",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("skipping path description missing %q: %s", want, got)
			}
		}
		for _, unwanted := range []string{"凭据冲突", "/home/ubuntu"} {
			if strings.Contains(got, unwanted) {
				t.Errorf("skipping path description leaked %q: %s", unwanted, got)
			}
		}
	})

	t.Run("skipping pathless reason keeps detail", func(t *testing.T) {
		got := SyncResultRowDescription(SyncItemResult{
			Tool: "dsh", Result: SyncResultBlocked, Class: "unwritable",
			Reason: "skipping DSH configuration: invalid YAML",
		})
		if !strings.Contains(got, "目录不可写（invalid YAML）") {
			t.Errorf("pathless skipping description missing category/detail: %s", got)
		}
		if strings.Contains(got, "凭据冲突") || strings.Contains(got, "DSH configuration 目录不可写") {
			t.Errorf("pathless skipping description misclassified: %s", got)
		}
	})

	t.Run("cannot write pathless prefix keeps detail", func(t *testing.T) {
		got := SyncResultRowDescription(SyncItemResult{
			Tool: "dsh", Result: SyncResultUnwritten, Class: "unwritable",
			Reason: "cannot write DSH configuration: disk full",
		})
		if !strings.Contains(got, "目录不可写（disk full）") {
			t.Errorf("pathless cannot-write description missing category/detail: %s", got)
		}
		if strings.Contains(got, "DSH configuration 目录不可写") {
			t.Errorf("pathless cannot-write treated label as path: %s", got)
		}
	})

	t.Run("credential update skip keeps conflict label and detail", func(t *testing.T) {
		got := SyncResultRowDescription(SyncItemResult{
			Tool: "codex", Result: SyncResultBlocked, Class: "credential_conflict",
			Reason: "skipping Codex update: changing base URL would send existing credential key(s) [ANTHROPIC_AUTH_TOKEN] to the new address; remove or update these keys (or set MAGPIE_API_KEY) and rerun",
		})
		if !strings.Contains(got, "Codex 凭据冲突（已有凭据会发送到新地址）") {
			t.Errorf("credential conflict description missing path/category/detail: %s", got)
		}
		if strings.Contains(got, "skipping") || strings.Contains(got, "changing base URL") {
			t.Errorf("credential conflict description kept raw English: %s", got)
		}
	})
}

func TestSyncViewHeaderPendingSyncAndScopeReasons(t *testing.T) {
	view := SyncPageView{
		PendingSync: true,
		LastSync: &SyncResultView{
			At: "2026-12-23T08:30:00Z", Status: SyncStatusWritten, WrittenCount: 2,
			Targets: []string{"dsh", "codex"},
		},
	}
	if got := view.HeaderLabel(); got != "待同步" {
		t.Errorf("HeaderLabel = %q", got)
	}
	if got := view.HeaderTone(); got != "warn" {
		t.Errorf("HeaderTone = %q", got)
	}
	if got := view.LastSyncLabel(); got != "2 款已写入" {
		t.Errorf("LastSyncLabel = %q", got)
	}
	if got := view.LastSyncTone(); got != "ok" {
		t.Errorf("LastSyncTone = %q", got)
	}

	empty := SyncPageView{
		Entry:  SyncEntryView{Ready: true, QueryReady: true},
		Source: SyncSourceView{ModelsReady: true},
	}
	if got := empty.ScopePreviewReason(); got != "请至少选择一款工具。" {
		t.Errorf("empty scope reason = %q", got)
	}
	targets := empty
	targets.ConfirmedScope = &SyncScopeView{Targets: []string{"dsh"}}
	if got := targets.ScopePreviewReason(); got != "请至少选择一类同步内容。" {
		t.Errorf("no-content scope reason = %q", got)
	}
	noQuery := targets
	noQuery.Entry.QueryReady = false
	noQuery.ConfirmedScope = &SyncScopeView{Targets: []string{"dsh"}, Contents: []string{"mcp"}}
	if got := noQuery.ScopePreviewReason(); got != "正在自动查询密钥，请稍候。" {
		t.Errorf("no-query reason = %q", got)
	}
	noModels := noQuery
	noModels.Entry.QueryReady = true
	noModels.Source.ModelsReady = false
	noModels.ConfirmedScope = &SyncScopeView{Targets: []string{"dsh"}, Contents: []string{"models"}}
	if got := noModels.ScopePreviewReason(); got != "正在自动刷新模型目录，请稍候或只同步 MCP。" {
		t.Errorf("no-models reason = %q", got)
	}
	noDefault := noModels
	noDefault.Source.ModelsReady = true
	noDefault.Models = []SyncModelOption{{ID: "demo/base"}}
	noDefault.ConfirmedScope = &SyncScopeView{Targets: []string{"dsh"}, Contents: []string{"models"}, ChangeDefault: true}
	if got := noDefault.ScopePreviewReason(); got != "请选择要切换到的默认模型。" {
		t.Errorf("no-default reason = %q", got)
	}
	noDefault.ConfirmedScope.DefaultModel = "demo/base"
	if got := noDefault.ScopePreviewReason(); got != "预览不会写入文件。" {
		t.Errorf("ready reason = %q", got)
	}
	mcpOnly := SyncPageView{ConfirmedScope: &SyncScopeView{Contents: []string{"mcp"}}}
	if mcpOnly.ShowDefaultRow() {
		t.Error("MCP-only scope should hide the default model row")
	}
}

func TestApplySyncOverviewStates(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC)
	at := "2026-12-23T08:30:00Z"
	cases := []struct {
		name        string
		view        SyncPageView
		label       string
		tone        string
		detail      string
		lastStatus  string
		pendingSync bool
		resultLink  bool
	}{
		{
			name: "no last sync", view: SyncPageView{},
			label: "尚未同步", detail: "暂无记录 · 未选择工具",
		},
		{
			name: "written", view: SyncPageView{LastSync: &SyncResultView{At: at, Status: SyncStatusWritten, WrittenCount: 2, Targets: []string{"dsh", "codex"}}},
			label: "2 款已写入", tone: "ok", detail: "12-23 08:30 · DSH、Codex", lastStatus: SyncStatusWritten,
		},
		{
			name: "partial shows result link", view: SyncPageView{LastSync: &SyncResultView{At: at, Status: SyncStatusPartial, Targets: []string{"dsh", "claude"}}},
			label: "部分完成", tone: "warn", detail: "12-23 08:30 · DSH、Claude Code", lastStatus: SyncStatusPartial, resultLink: true,
		},
		{
			name: "unwritten shows result link", view: SyncPageView{LastSync: &SyncResultView{At: at, Status: SyncStatusUnwritten, Targets: []string{"dsh"}}},
			label: "未写入", tone: "warn", detail: "12-23 08:30 · DSH", lastStatus: SyncStatusUnwritten, resultLink: true,
		},
		{
			name: "pending result shows result link", view: SyncPageView{LastSync: &SyncResultView{At: at, Status: SyncResultPending, Pending: true, Targets: []string{"dsh"}}},
			label: "结果待核实", tone: "warn", detail: "12-23 08:30 · DSH", lastStatus: SyncResultPending, resultLink: true,
		},
		{
			name:  "pending sync keeps last sync detail",
			view:  SyncPageView{PendingSync: true, LastSync: &SyncResultView{At: at, Status: SyncStatusWritten, WrittenCount: 1, Targets: []string{"dsh"}}},
			label: "待同步", tone: "warn", detail: "12-23 08:30 · DSH", lastStatus: SyncStatusWritten, pendingSync: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			overview := &Overview{}
			applySyncOverview(overview, tc.view, now)
			card := overview.Sync
			if card == nil {
				t.Fatal("sync overview card missing")
			}
			if card.Label != tc.label || card.Tone != tc.tone || card.Detail != tc.detail ||
				card.LastStatus != tc.lastStatus || card.PendingSync != tc.pendingSync ||
				card.ShowResultLink != tc.resultLink {
				t.Fatalf("card = %+v, want label=%q tone=%q detail=%q status=%q pending=%v link=%v",
					card, tc.label, tc.tone, tc.detail, tc.lastStatus, tc.pendingSync, tc.resultLink)
			}
		})
	}
}

func TestSyncRollupStatusCountsRecoveredAsFailure(t *testing.T) {
	cases := []struct {
		name  string
		items []SyncItemResult
		want  string
	}{
		{"all written", []SyncItemResult{{Result: SyncResultWritten}, {Result: SyncResultWritten}}, SyncStatusWritten},
		{"written and skipped", []SyncItemResult{{Result: SyncResultWritten}, {Result: SyncResultSkipped}}, SyncStatusPartial},
		{"written and recovered", []SyncItemResult{{Result: SyncResultWritten}, {Result: SyncResultRecovered}}, SyncStatusPartial},
		{"recovered only", []SyncItemResult{{Result: SyncResultRecovered}}, SyncStatusUnwritten},
		{"restore failed", []SyncItemResult{{Result: SyncResultWritten}, {Result: SyncResultRestoreFailed}}, SyncStatusPartial},
		{"all unchanged", []SyncItemResult{{Result: SyncResultUnchanged}}, SyncStatusUnchanged},
		{"all skipped", []SyncItemResult{{Result: SyncResultSkipped}}, SyncStatusUnwritten},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := syncRollupStatus(tc.items); got != tc.want {
				t.Errorf("syncRollupStatus = %q, want %q", got, tc.want)
			}
		})
	}
}
