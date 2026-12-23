package web

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestPlanAConsoleTemplatesAndStaticAssets(t *testing.T) {
	read := func(name string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join("templates", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	overview := read("overview.html")
	for _, want := range []string{
		`class="shell"`, `class="nav"`, `class="tiles"`, `class="grid g2 ov"`,
		`id="overview-multica-card"`, `id="magpie-card"`, `id="refresh"`,
		`class="cli-row"`, `data-cli-name=`, `data-cli-state="loading"`, `id="state-store"`,
	} {
		if !strings.Contains(overview, want) {
			t.Errorf("overview.html missing Plan A marker %q", want)
		}
	}
	for _, want := range []string{`id="overview-go-sync"`, `{{if .GoSync}}`, `/sync`} {
		if !strings.Contains(overview, want) {
			t.Errorf("overview.html missing sync entry marker %q", want)
		}
	}
	if strings.Contains(overview, "查看全部记录") {
		t.Error("overview.html still renders removed controls")
	}

	multica := read("multica.html")
	for _, want := range []string{
		`class="shell"`, `id="open-multica-edit"`, `id="multica-edit-drawer"`,
		`id="multica-edit-scrim"`, `id="multica-edit-close"`, `id="connection-discard"`,
		`id="connection-save"`, `id="unsaved-dialog"`, `id="unsaved-continue"`, `id="unsaved-discard"`,
		`aria-modal="true"`, `aria-label="修改 Multica 连接"`,
	} {
		if !strings.Contains(multica, want) {
			t.Errorf("multica.html missing Plan A marker %q", want)
		}
	}
	for _, forbidden := range []string{`id="dirty-dialog"`, `id="dirty-hint"`, `id="edit-card"`} {
		if strings.Contains(multica, forbidden) {
			t.Errorf("multica.html still renders removed draft markup %q", forbidden)
		}
	}
	if strings.Contains(multica, "去同步") || strings.Contains(multica, "候选默认模型") {
		t.Error("multica.html still renders D-stage controls")
	}

	magpie := read("magpie.html")
	for _, want := range []string{
		`class="shell"`, `id="open-magpie-edit"`, `id="magpie-edit-drawer"`,
		`id="magpie-edit-scrim"`, `id="magpie-edit-cancel"`, `id="magpie-model-search"`,
		`id="magpie-model-search-empty"`, `id="magpie-top-models-content"`, `id="unsaved-dialog"`,
		`aria-modal="true"`, `aria-label="修改 Magpie 连接"`, `id="magpie-confirm-cancel" autofocus`,
		`配置密钥后才能查询用量与额度。`, `配置密钥后才能显示模型目录。`,
	} {
		if !strings.Contains(magpie, want) {
			t.Errorf("magpie.html missing Plan A marker %q", want)
		}
	}
	for _, forbidden := range []string{`id="dirty-dialog"`, "候选默认模型", "查看全部记录"} {
		if strings.Contains(magpie, forbidden) {
			t.Errorf("magpie.html still renders removed control %q", forbidden)
		}
	}
	for _, want := range []string{`id="magpie-go-sync"`, `{{if .View.GoSync}}`, `/sync`} {
		if !strings.Contains(magpie, want) {
			t.Errorf("magpie.html missing conditional sync entry marker %q", want)
		}
	}

	login := read("login.html")
	for _, want := range []string{`class="lwrap"`, `class="lcard"`, `id="login-form"`, `id="login-submit" class="primary" type="submit" disabled`} {
		if !strings.Contains(login, want) {
			t.Errorf("login.html missing Plan A marker %q", want)
		}
	}
	if strings.Contains(login, "center-card") || strings.Contains(login, "center") {
		t.Error("login.html still renders pre-Plan-A login layout")
	}

	syncPage := read("sync.html")
	for _, want := range []string{`class="shell"`, `class="nav"`, `id="sync-page"`, `工具同步`, `href="/"`} {
		if !strings.Contains(syncPage, want) {
			t.Errorf("sync.html missing marker %q", want)
		}
	}
	entries, err := os.ReadDir("templates")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".html" {
			continue
		}
		if entry.Name() == "placeholder.html" {
			t.Error("templates/placeholder.html still exists")
			continue
		}
		raw, readErr := os.ReadFile(filepath.Join("templates", entry.Name()))
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(string(raw), "尚未开放") {
			t.Errorf("templates/%s still contains placeholder copy", entry.Name())
		}
	}

	cssRaw, err := os.ReadFile(filepath.Join("static", "app.css"))
	if err != nil {
		t.Fatal(err)
	}
	css := string(cssRaw)
	for _, want := range []string{
		`[hidden]{display:none!important}`, `@media(max-width:1100px)`, `.drawer`, `.search`,
		`progress.pbar.err`, `.grid.g2,.grid.g3,.tiles,.split`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing Plan A style marker %q", want)
		}
	}

	jsRaw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	js := string(jsRaw)
	for _, want := range []string{
		`getElementById("multica-edit-drawer")`, `getElementById("magpie-edit-drawer")`,
		`getElementById("magpie-model-search")`, `getElementById("unsaved-dialog")`,
		`getElementById("magpie-top-models-content")`,
	} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js missing Plan A interaction marker %q", want)
		}
	}
}

func TestPlanAMulticaPageRendersShellAndEditDrawer(t *testing.T) {
	srv, _ := newTestServer(t)
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/multica", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /multica status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`class="shell"`, `id="open-multica-edit"`, `id="multica-edit-drawer"`,
		`id="multica-edit-scrim"`, `id="unsaved-dialog"`, `已保存的连接`,
		`保存即接管：不会登录、不会启动 daemon，也不会改写宿主 .env。`,
		`id="multica-pat"`, `placeholder="请输入 PAT"`, `id="connection-discard" class="btn">取消</button>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("Multica page missing %q", want)
		}
	}
	for _, forbidden := range []string{`id="dirty-dialog"`, `id="dirty-hint"`, `id="edit-card"`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("Multica page still renders removed markup %q", forbidden)
		}
	}
}

func TestPlanAOverviewPageRendersShellTilesAndMainCards(t *testing.T) {
	srv, _ := newTestServer(t)
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET / status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`class="shell"`, `class="tiles"`, `id="overview-multica-card"`, `id="magpie-card"`,
		`命令行工具`, `data-cli-list`, `查看连接`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview page missing %q", want)
		}
	}
	if strings.Contains(body, "去同步") || strings.Contains(body, "查看全部记录") {
		t.Error("overview page rendered D-stage sync controls")
	}
}

func TestPlanAMagpiePageRendersShellDrawerSearchAndStatus(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, _ := startMagpieBEnv(t, g, nil)
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/magpie", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /magpie status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`class="shell"`, `id="open-magpie-edit"`, `id="magpie-edit-drawer"`,
		`id="magpie-edit-scrim"`, `id="magpie-model-search"`, `id="magpie-top-models-content"`,
		`id="unsaved-dialog"`, `id="magpie-confirm-cancel" autofocus`,
		`id="magpie-query-button"`, `id="magpie-models-button"`, `id="magpie-key-state"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("Magpie page missing %q", want)
		}
	}
	for _, forbidden := range []string{`id="dirty-dialog"`, "去同步", "候选默认模型", "查看全部记录"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("Magpie page rendered removed control %q", forbidden)
		}
	}
}

func TestMagpieProgressBarsUseExhaustedColorAndTextFallback(t *testing.T) {
	q := &MagpieQueryView{
		Limits: []MagpieLimit{
			{Period: "今天", Tokens: "500", TokenLimit: "1000", Exhausted: "已耗尽"},
			{Period: "7 天", Tokens: "未知", TokenLimit: "1000", Cost: "未知", CostLimit: "未知", Exhausted: "未耗尽"},
			{Period: "总额", Tokens: "未知", TokenLimit: "未知", Cost: "US$0.25", CostLimit: "US$1", Exhausted: "未耗尽"},
		},
		Top: []MagpieTopModel{{ID: "a", Tokens: "10"}, {ID: "b", Tokens: "20"}, {ID: "c", Tokens: "未知"}},
	}
	bars := q.LimitBars()
	if len(bars) != 3 {
		t.Fatalf("limit bars = %d, want 3", len(bars))
	}
	if !bars[0].HasBar || bars[0].Percent != 50 || !bars[0].Exhausted {
		t.Errorf("token limit bar = %+v", bars[0])
	}
	if bars[1].HasBar {
		t.Errorf("missing-number limit rendered a bar: %+v", bars[1])
	}
	if !bars[2].HasBar || bars[2].Percent != 25 || bars[2].Exhausted {
		t.Errorf("cost fallback bar = %+v", bars[2])
	}
	tops := q.TopBars()
	if len(tops) != 3 || !tops[0].HasBar || tops[0].Percent != 50 || !tops[1].HasBar || tops[1].Percent != 100 || tops[2].HasBar {
		t.Errorf("top model bars = %+v", tops)
	}
	html := renderMagpieTestTemplate(t, "magpie-query-result", MagpiePageView{Query: q, KeyConfigured: true})
	for _, want := range []string{
		`<progress class="pbar err" value="50" max="100">50%</progress>`,
		`<progress class="pbar" value="25" max="100">25%</progress>`,
		`style=`,
	} {
		if want == `style=` {
			if strings.Contains(html, want) {
				t.Error("query fragment used inline style for progress bars")
			}
			continue
		}
		if !strings.Contains(html, want) {
			t.Errorf("query fragment missing %q", want)
		}
	}
	if strings.Count(html, "<progress") != 4 {
		// Two valid limit bars plus two valid top-model bars; missing-number
		// entries render text only.
		t.Errorf("query fragment progress count = %d, want 4", strings.Count(html, "<progress"))
	}
}

func TestPlanAShellDotsComeFromExistingRenderedState(t *testing.T) {
	if got := shellStateTone("ready"); got != "ok" {
		t.Errorf("ready shell tone = %q, want ok", got)
	}
	if got := shellStateTone("read_only"); got != "warn" {
		t.Errorf("read-only shell tone = %q, want warn", got)
	}
	if got := shellMulticaDotFromOverview(&OverviewMultica{DaemonRunning: true, Notice: &OverviewNotice{Priority: "运行正常"}}); got != "ok" {
		t.Errorf("running Multica dot = %q, want ok", got)
	}
	if got := shellMulticaDotFromOverview(&OverviewMultica{DaemonRunning: true, Notice: &OverviewNotice{Priority: "待登录"}}); got != "warn" {
		t.Errorf("Multica notice dot = %q, want warn", got)
	}
	if got := shellMulticaDotFromOverview(&OverviewMultica{}); got != "" {
		t.Errorf("stopped Multica dot = %q, want empty", got)
	}
	if got := shellMulticaDotFromView(nil); got != "" {
		t.Errorf("nil Multica view dot = %q, want empty", got)
	}
	for _, state := range []string{MagpieStateRecovery, MagpieStateDisabled} {
		if got := shellMagpieDotFromOverview(&OverviewMagpie{State: state}); got != "warn" {
			t.Errorf("Magpie %s dot = %q, want warn", state, got)
		}
	}
	for _, status := range []string{"partial", "failed"} {
		card := &OverviewMagpie{State: MagpieStateInherited, StartupRender: &MagpieStartupRenderView{Status: status}}
		if got := shellMagpieDotFromOverview(card); got != "warn" {
			t.Errorf("Magpie startup %s dot = %q, want warn", status, got)
		}
	}
	for _, state := range []string{MagpieStateUnconfigured, MagpieStateTakeover} {
		if got := shellMagpieDotFromOverview(&OverviewMagpie{State: state}); got != "" {
			t.Errorf("Magpie %s dot = %q, want empty", state, got)
		}
	}
}

func TestPlanAButtonsUseSharedButtonStyles(t *testing.T) {
	files := []string{"login.html", "overview.html", "multica.html", "magpie.html", "sync.html"}
	tagRE := regexp.MustCompile(`(?s)<button\b[^>]*>`)
	attrRE := regexp.MustCompile(`([A-Za-z0-9_-]+)="([^"]*)"`)
	seen := 0
	for _, name := range files {
		raw, err := os.ReadFile(filepath.Join("templates", name))
		if err != nil {
			t.Fatal(err)
		}
		buttons := tagRE.FindAllString(string(raw), -1)
		if len(buttons) == 0 {
			t.Errorf("%s contains no buttons; test would be vacuous", name)
		}
		for _, tag := range buttons {
			seen++
			attrs := map[string]string{}
			for _, match := range attrRE.FindAllStringSubmatch(tag, -1) {
				attrs[match[1]] = match[2]
			}
			class := attrs["class"]
			fields := strings.Fields(class)
			hasBtn := false
			for _, field := range fields {
				if field == "btn" {
					hasBtn = true
					break
				}
			}
			if hasBtn {
				continue
			}
			exception := false
			switch {
			case name == "login.html" && attrs["id"] == "login-submit" && class == "primary":
				exception = true
			case class == "xbtn":
				exception = true
			case name == "overview.html" && class == "cli-retry lnk":
				exception = true
			}
			if !exception {
				t.Errorf("%s button without btn style: %s", name, tag)
			}
		}
	}
	if seen == 0 {
		t.Fatal("no buttons checked")
	}
}

func TestOverviewSummaryTilesShowStatusDots(t *testing.T) {
	srv, _ := newTestServer(t)
	render := func(ov Overview) string {
		t.Helper()
		var buf bytes.Buffer
		if err := srv.overviewTmpl.Execute(&buf, overviewPageData{Overview: ov}); err != nil {
			t.Fatalf("render overview template: %v", err)
		}
		return buf.String()
	}
	cases := []struct {
		name string
		ov   Overview
		want string
	}{
		{
			name: "daemon running",
			ov:   Overview{Multica: &OverviewMultica{DaemonRunning: true}},
			want: `<span class="tval"><i class="led ok"></i><strong>运行中</strong></span>`,
		},
		{
			name: "daemon error",
			ov:   Overview{Multica: &OverviewMultica{State: MulticaStateDaemonError}},
			want: `<span class="tval"><i class="led warn"></i><strong>daemon 异常</strong></span>`,
		},
		{
			name: "daemon failure",
			ov:   Overview{Multica: &OverviewMultica{DaemonFailure: &FailureInfo{Class: FailureCLI}}},
			want: `<span class="tval"><i class="led warn"></i><strong>daemon 异常</strong></span>`,
		},
		{
			name: "daemon stopped",
			ov:   Overview{Multica: &OverviewMultica{State: "stopped"}},
			want: `<span class="tval"><i class="led"></i><strong>已停止</strong></span>`,
		},
		{
			name: "daemon unstarted",
			ov:   Overview{},
			want: `<span class="tval"><i class="led"></i><strong>未启动</strong></span>`,
		},
		{
			name: "login success",
			ov:   Overview{Multica: &OverviewMultica{LastLogin: &ResultSummary{Status: "成功"}}},
			want: `<span class="tval"><i class="led ok"></i><strong>成功</strong></span>`,
		},
		{
			name: "login failure",
			ov:   Overview{Multica: &OverviewMultica{LastLogin: &ResultSummary{Status: "失败"}}},
			want: `<span class="tval"><i class="led warn"></i><strong>失败</strong></span>`,
		},
		{
			name: "login no record",
			ov:   Overview{},
			want: `<span class="tval"><i class="led"></i><strong>暂无记录</strong></span>`,
		},
		{
			name: "sync not started",
			ov:   Overview{},
			want: `<span class="tval"><i class="led"></i><strong>尚未同步</strong></span>`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			html := render(tc.ov)
			if !strings.Contains(html, tc.want) {
				t.Errorf("overview tile marker missing %q", tc.want)
			}
		})
	}
}

func TestPlanAStatusDotsAreNeverStyledAsBoxes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.css"))
	if err != nil {
		t.Fatal(err)
	}
	css := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(raw), "")
	for _, selector := range cssSelectorPreludes(css) {
		for _, complex := range splitTopLevelCSS(selector, ',') {
			for _, compound := range splitCSSCompounds(complex) {
				switch compound {
				case ".warn", ".error", ".notice":
					t.Errorf("app.css has bare box selector %q in %q; scope it so .dot/.led never receive box styles", compound, strings.TrimSpace(selector))
				}
			}
		}
	}
	for _, want := range []string{
		".dot{display:inline-block;width:8px;height:8px;border-radius:50%;background:var(--ln2);flex:none;padding:0;border:0}",
		".dot.warn{background:var(--wn)}",
		".led{width:9px;height:9px;border-radius:50%;background:var(--ln2);flex:none;display:inline-block;padding:0;border:0}",
		".led.warn{background:var(--wn)}",
		".warn:where(:not(.dot):not(.led)){",
		".error:where(:not(.dot):not(.led)){",
		".notice:where(:not(.dot):not(.led)){",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing status marker guard %q", want)
		}
	}
}

func cssSelectorPreludes(css string) []string {
	var out []string
	start := 0
	depth := 0
	for i := 0; i < len(css); i++ {
		switch css[i] {
		case '{':
			prelude := strings.TrimSpace(css[start:i])
			if prelude != "" && !strings.HasPrefix(prelude, "@") {
				out = append(out, prelude)
			}
			depth++
			start = i + 1
		case '}':
			depth--
			if depth < 0 {
				depth = 0
			}
			start = i + 1
		case ';':
			if depth == 0 {
				start = i + 1
			}
		}
	}
	return out
}

func splitTopLevelCSS(value string, separator byte) []string {
	var out []string
	start := 0
	paren := 0
	for i := 0; i < len(value); i++ {
		switch value[i] {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		default:
			if value[i] == separator && paren == 0 {
				out = append(out, value[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, value[start:])
	return out
}

func splitCSSCompounds(selector string) []string {
	var out []string
	start := 0
	paren := 0
	flush := func(end int) {
		if compound := strings.TrimSpace(selector[start:end]); compound != "" {
			out = append(out, compound)
		}
	}
	for i := 0; i < len(selector); i++ {
		switch selector[i] {
		case '(':
			paren++
		case ')':
			if paren > 0 {
				paren--
			}
		case ' ', '\t', '\n', '\r', '>', '+', '~':
			if paren == 0 {
				flush(i)
				start = i + 1
			}
		}
	}
	flush(len(selector))
	return out
}
