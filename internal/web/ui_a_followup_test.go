package web

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func executeTestPage(t *testing.T, name string, data any) string {
	t.Helper()
	tmpl, err := parsePageTemplate(name)
	if err != nil {
		t.Fatalf("parse %s template: %v", name, err)
	}
	var buffer bytes.Buffer
	if err := tmpl.Execute(&buffer, data); err != nil {
		t.Fatalf("execute %s template: %v", name, err)
	}
	return buffer.String()
}

func TestOverviewNoticeBannerVariants(t *testing.T) {
	cases := []struct {
		name       string
		priority   string
		wantClass  string
		wantIcon   string
		wantBanner bool
	}{
		{name: "running normal hides banner", priority: "运行正常"},
		{name: "disabled uses info banner", priority: "已停用", wantClass: `class="hero notice-priority info"`, wantIcon: `href="#i-info"`, wantBanner: true},
		{name: "manual recovery uses warning banner", priority: "需人工恢复", wantClass: `class="hero notice-priority"`, wantIcon: `href="#i-alert"`, wantBanner: true},
		{name: "login issue uses warning banner", priority: "待登录", wantClass: `class="hero notice-priority"`, wantIcon: `href="#i-alert"`, wantBanner: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			html := executeTestPage(t, "overview", overviewPageData{
				Overview: Overview{
					Hostname:     "host",
					UpdatedLabel: "09:00 UTC",
					Multica: &OverviewMultica{
						State: MulticaStateRunning,
						Label: "运行中",
						Notice: &OverviewNotice{
							Priority: tc.priority,
							Message:  "通知内容",
							Action:   "查看",
							Href:     "/multica",
						},
					},
				},
				CSRF: "csrf",
			})
			if !tc.wantBanner {
				if strings.Contains(html, `data-notice-priority=`) || strings.Contains(html, "hero notice-priority") {
					t.Fatalf("overview rendered a notice banner for %q:\n%s", tc.priority, html)
				}
				return
			}
			for _, want := range []string{
				tc.wantClass,
				tc.wantIcon,
				`data-notice-priority="` + tc.priority + `"`,
				"<strong>" + tc.priority + "</strong>",
				"<span>通知内容</span>",
			} {
				if !strings.Contains(html, want) {
					t.Errorf("overview notice banner missing %q:\n%s", want, html)
				}
			}
			if tc.priority == "已停用" && strings.Contains(html, `href="#i-alert"`) {
				t.Errorf("disabled notice used alert icon instead of info:\n%s", html)
			}
			if tc.priority != "已停用" && strings.Contains(html, `href="#i-info"`) {
				t.Errorf("warning notice used info icon:\n%s", html)
			}
		})
	}
}

func TestOverviewAdminTimeTemplateRendering(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	html := executeTestPage(t, "overview", overviewPageData{
		Now: now,
		Overview: Overview{
			Hostname:     "host",
			GeneratedAt:  "2026-12-23T09:35:00Z",
			UpdatedLabel: "ignored",
			Multica: &OverviewMultica{
				State: MulticaStateRunning,
				LastLogin: &ResultSummary{
					At:     "2025-12-31T23:59:00Z",
					Status: "成功",
					Detail: "登录成功",
				},
			},
		},
		CSRF: "csrf",
	})
	for _, want := range []string{
		`<time title="2026-12-23 09:35:00 UTC" datetime="2026-12-23T09:35:00Z">12-23 09:35</time> 更新`,
		`<time title="2025-12-31 23:59:00 UTC" datetime="2025-12-31T23:59:00Z">2025-12-31 23:59</time> · 登录成功`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("overview admin time rendering missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, "ignored") {
		t.Error("overview title line used UpdatedLabel instead of formatted GeneratedAt")
	}

	raw := executeTestPage(t, "overview", overviewPageData{
		Now: now,
		Overview: Overview{
			Hostname:    "host",
			GeneratedAt: "legacy-generated",
			Multica: &OverviewMultica{
				State: MulticaStateRunning,
				LastLogin: &ResultSummary{
					At:     "刚刚",
					Status: "成功",
					Detail: "登录成功",
				},
			},
		},
		CSRF: "csrf",
	})
	for _, want := range []string{
		`title="legacy-generated"`, `>legacy-generated</time> 更新`,
		`title="刚刚"`, `>刚刚</time> · 登录成功`,
	} {
		if !strings.Contains(raw, want) {
			t.Errorf("overview unparseable time did not render verbatim: missing %q:\n%s", want, raw)
		}
	}
}

func TestMulticaPageHeroBannersAndDaemonDetails(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	base := func() MulticaPageView {
		return MulticaPageView{
			Profile: "main",
			SourcesView: map[string]string{
				"profile_login":     "已配置",
				"env_token":         "未配置",
				"secret_file_label": "挂载 PAT",
				"secret_file":       "未配置",
			},
			Version: VersionGate{Verified: true, Version: "0.17.1"},
		}
	}

	t.Run("manual recovery hero suppresses duplicated reason and next step", func(t *testing.T) {
		view := base()
		view.Status = MulticaStatusView{
			State:          MulticaStateRecovery,
			Label:          "需人工恢复",
			ManualRecovery: true,
			BlockedReason:  "运行标记损坏",
			RecoveryAction: "请修复运行标记后重启服务。",
			Reason:         "运行标记损坏",
			NextStep:       "请修复运行标记后重启服务。",
		}
		view.LastLogin = &ResultSummary{At: "2026-12-23T09:35:00Z", Status: "成功", Detail: "登录成功"}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`class="hero banner" data-status-state="manual_recovery" role="alert"`,
			"<strong>需人工恢复</strong>",
			"<span>运行标记损坏。请修复运行标记后重启服务。</span>",
			`<time title="2026-12-23 09:35:00 UTC" datetime="2026-12-23T09:35:00Z">12-23 09:35</time>`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("manual recovery page missing %q:\n%s", want, html)
			}
		}
		for _, unwanted := range []string{`class="warn banner"`, `class="status-line"`, "原因：", "下一步：", `id="daemon-card"`} {
			if strings.Contains(html, unwanted) {
				t.Errorf("manual recovery page repeated %q:\n%s", unwanted, html)
			}
		}
		if got := strings.Count(html, "运行标记损坏"); got != 1 {
			t.Errorf("manual recovery reason rendered %d times, want 1", got)
		}
	})

	t.Run("lock held hero strips duplicated title prefix", func(t *testing.T) {
		view := base()
		view.Status = MulticaStatusView{
			State:       MulticaStateNeedLogin,
			Label:       "待登录",
			LockHeld:    true,
			LockMessage: "另一个入口持有运行锁；当前页面只读，不会登录、不会启动 daemon。请等待另一个入口结束后重启服务。",
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`class="hero banner" data-status-state="need_login" role="alert"`,
			"<strong>另一个入口持有运行锁</strong>",
			"<span>当前不会登录、不会启动 daemon、不会修改凭据。请等待另一个入口结束后重启服务。</span>",
		} {
			if !strings.Contains(html, want) {
				t.Errorf("lock held page missing %q:\n%s", want, html)
			}
		}
		if got := strings.Count(html, "另一个入口持有运行锁"); got != 1 {
			t.Errorf("lock title rendered %d times, want 1", got)
		}
	})

	t.Run("daemon details omit status and summary and hide when empty", func(t *testing.T) {
		view := base()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Label: "运行中", Mode: ConnectionModeInherited, DaemonRunning: true}
		empty := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if strings.Contains(empty, `id="daemon-card"`) {
			t.Errorf("empty daemon details were not hidden:\n%s", empty)
		}

		view.Daemon = DaemonStatusView{
			Running:       true,
			Label:         "运行中",
			StatusSummary: "原始摘要不应显示",
			Workspaces:    2,
			Version:       "0.17.1",
			Device:        "dev-test",
			LastExit:      "上次退出：信号 9",
		}
		view.DaemonImpact = "停止 daemon 会中断运行中的任务。"
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="daemon-card"`,
			`id="overview-registered-workspaces">2 个`,
			`id="overview-device-name">dev-test</span>`,
			"版本</dt><dd>0.17.1</dd>",
			"上次退出：信号 9",
			"停止 daemon 会中断运行中的任务。",
		} {
			if !strings.Contains(html, want) {
				t.Errorf("daemon details missing %q:\n%s", want, html)
			}
		}
		for _, unwanted := range []string{"状态：", "摘要：", "原始摘要不应显示"} {
			if strings.Contains(html, unwanted) {
				t.Errorf("daemon details still rendered %q:\n%s", unwanted, html)
			}
		}
	})
}

func TestMagpiePageStructureAndUnknownLabels(t *testing.T) {
	now := time.Date(2026, 12, 23, 16, 32, 0, 0, time.FixedZone("UTC+8", 8*3600))
	unconfigured := executeTestPage(t, "magpie", magpiePageData{
		View: MagpiePageView{Status: MagpieStatusView{State: MagpieStateUnconfigured, Label: "未配置 Magpie"}},
		CSRF: "csrf",
	})
	for _, want := range []string{
		`id="magpie-title-line"`,
		"未配置 Magpie",
		`id="magpie-key-state">未配置</b>`,
		`id="magpie-gateway-version">尚未查询</b>`,
		`id="magpie-status-body" data-status-state="unconfigured" data-startup-render-status="" hidden`,
		`data-auto-refresh="false"`,
	} {
		if !strings.Contains(unconfigured, want) {
			t.Errorf("unconfigured Magpie page missing %q:\n%s", want, unconfigured)
		}
	}
	for _, unwanted := range []string{
		"未配置（未配置）", `id="magpie-status-card"`, `class="status-line"`, "当前地址：", "当前状态",
	} {
		if strings.Contains(unconfigured, unwanted) {
			t.Errorf("unconfigured Magpie page still rendered %q:\n%s", unwanted, unconfigured)
		}
	}

	raw := decodeMagpieTestJSON(t, `{"name":"示例","version":"v1.2","readOnly":false,"models":[{"id":"m1","label":"未知"}],"tiers":{},"limits":[],"topModels":[{"model":"m1","tokens":1}],"usage":{}}`)
	query, failure := parseMagpieQueryResponse(raw, now)
	if failure != nil {
		t.Fatalf("parse query: %+v", failure)
	}
	view := MagpiePageView{
		Query:         query,
		KeyConfigured: true,
		KeySource:     "Web 管理 · 重建后保留",
		Status:        MagpieStatusView{State: MagpieStateTakeover, Label: "已接管", Mode: ConnectionModeTakeover},
	}
	html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
	for _, want := range []string{
		`密钥「示***」`,
		"2026-12-23 16:32 UTC+8 查询成功",
		`id="magpie-gateway-version">v1.2</b>`,
		`<article class="card magpie-more" id="magpie-more">`,
		`<section class="magpie-more-block magpie-top-models" id="magpie-top-models">`,
		`<section class="magpie-more-block magpie-limits" id="magpie-limits">`,
		`<div class="grid g2">`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("queried Magpie page missing %q:\n%s", want, html)
		}
	}
	for _, unwanted := range []string{`magpie-key-models`, `密钥模型与档位`, `<small>未知</small>`} {
		if strings.Contains(html, unwanted) {
			t.Errorf("queried Magpie page still rendered %q:\n%s", unwanted, html)
		}
	}
}

func magpieStatusBodyFragment(t *testing.T, html string) string {
	t.Helper()
	start := strings.Index(html, `<div id="magpie-status-body"`)
	if start < 0 {
		t.Fatalf("magpie page missing status body:\n%s", html)
	}
	rest := html[start:]
	end := strings.Index(rest, `<details class="more">`)
	if end < 0 {
		t.Fatalf("magpie page missing status body boundary:\n%s", html)
	}
	return rest[:end]
}

func TestMagpieStatusAreaDedupesStartupMessages(t *testing.T) {
	const (
		invalidReason  = "MAGPIE_BASE_URL 不是有效的 HTTP 或 HTTPS 服务根地址。"
		invalidNext    = "请部署者修正环境变量，或在页面保存连接接管配置。"
		loopbackReason = "MAGPIE_BASE_URL 是回环或未指定地址，页面不能代为查询密钥和刷新模型，工具配置不受影响。"
		loopbackNext   = "需要页面查询时，请部署者修改 MAGPIE_BASE_URL，改用可经代理访问的地址。"
	)

	t.Run("failed startup box keeps one next step and shows status next step as gray line", func(t *testing.T) {
		view := MagpiePageView{
			KeyConfigured: true,
			Status: MagpieStatusView{
				State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited,
				Reason: invalidReason, NextStep: invalidNext,
			},
			StartupRender: &MagpieStartupRenderView{
				Status: "failed",
				Detail: "启动自动配置失败",
				Failure: &FailureInfo{
					Class:    "地址无效",
					Reason:   "MAGPIE 地址无效，未修改工具配置。\n详情：invalid MAGPIE_BASE_URL",
					NextStep: "请检查 MAGPIE_BASE_URL 环境变量后重试。",
				},
			},
		}
		html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
		status := magpieStatusBodyFragment(t, html)
		if got := strings.Count(status, "下一步："); got != 1 {
			t.Errorf("failed status area rendered %d 下一步 prefixes, want 1:\n%s", got, status)
		}
		for _, want := range []string{
			`<div class="error" data-magpie-startup="failed" role="alert">`,
			`<b>地址无效</b>`,
			`下一步：请检查 MAGPIE_BASE_URL 环境变量后重试。`,
			`<p class="muted">` + invalidNext + `</p>`,
		} {
			if !strings.Contains(status, want) {
				t.Errorf("failed status area missing %q:\n%s", want, status)
			}
		}
		for _, unwanted := range []string{
			invalidReason,
			`下一步：` + invalidNext,
		} {
			if strings.Contains(status, unwanted) {
				t.Errorf("failed status area repeated %q:\n%s", unwanted, status)
			}
		}
	})

	t.Run("partial startup box merges status reason and next step into one gray line", func(t *testing.T) {
		view := MagpiePageView{
			KeyConfigured: true,
			Status: MagpieStatusView{
				State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited,
				Reason: loopbackReason, NextStep: loopbackNext,
			},
			StartupRender: &MagpieStartupRenderView{
				Status: "partial",
				Detail: "部分完成",
				Failure: &FailureInfo{
					Class:    "模型列表没有取到",
					Reason:   "DSH、Codex 已配置；模型列表没有取到，可用模型清单没有更新。\n详情：gateway returned 500",
					NextStep: "工具已可使用。请检查 Magpie 网关的地址、密钥与模型列表接口后重试，重试不会重复写入。",
				},
			},
		}
		html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
		status := magpieStatusBodyFragment(t, html)
		if got := strings.Count(status, "下一步："); got != 1 {
			t.Errorf("partial status area rendered %d 下一步 prefixes, want 1:\n%s", got, status)
		}
		for _, want := range []string{
			`<div class="warn" role="status" data-magpie-startup="partial">`,
			`下一步：工具已可使用。`,
			`<p class="muted">` + loopbackReason + loopbackNext + `</p>`,
		} {
			if !strings.Contains(status, want) {
				t.Errorf("partial status area missing %q:\n%s", want, status)
			}
		}
		for _, unwanted := range []string{
			`<p class="muted">` + loopbackReason + `</p>`,
			`下一步：` + loopbackNext,
		} {
			if strings.Contains(status, unwanted) {
				t.Errorf("partial status area repeated %q:\n%s", unwanted, status)
			}
		}
	})

	t.Run("no startup box keeps status reason and next step as two lines", func(t *testing.T) {
		view := MagpiePageView{
			KeyConfigured: true,
			Status: MagpieStatusView{
				State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited,
				Reason: invalidReason, NextStep: invalidNext,
			},
		}
		html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
		status := magpieStatusBodyFragment(t, html)
		if got := strings.Count(status, "下一步："); got != 1 {
			t.Errorf("plain status area rendered %d 下一步 prefixes, want 1:\n%s", got, status)
		}
		for _, want := range []string{
			`<p class="muted">` + invalidReason + `</p>`,
			`<p class="muted">下一步：` + invalidNext + `</p>`,
		} {
			if !strings.Contains(status, want) {
				t.Errorf("plain status area missing %q:\n%s", want, status)
			}
		}
	})

	t.Run("gray line startup notification keeps status lines and puts retry in siderow", func(t *testing.T) {
		view := MagpiePageView{
			KeyConfigured: true,
			Status: MagpieStatusView{
				State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited,
				Reason: invalidReason, NextStep: invalidNext,
			},
			StartupRender: &MagpieStartupRenderView{
				Status: "pending",
				Detail: "等待启动自动配置",
				At:     "2026-12-23 16:32 UTC+8",
			},
		}
		html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
		status := magpieStatusBodyFragment(t, html)
		if got := strings.Count(status, "下一步："); got != 1 {
			t.Errorf("pending status area rendered %d 下一步 prefixes, want 1:\n%s", got, status)
		}
		for _, want := range []string{
			`<div class="siderow">`,
			`<p class="muted" data-magpie-startup="pending">等待启动自动配置 · 2026-12-23 16:32 UTC+8</p>`,
			`<button type="button" class="btn sm" data-magpie-retry="startup">重试</button>`,
			`<p class="muted">` + invalidReason + `</p>`,
			`<p class="muted">下一步：` + invalidNext + `</p>`,
		} {
			if !strings.Contains(status, want) {
				t.Errorf("pending status area missing %q:\n%s", want, status)
			}
		}
	})

	t.Run("unconfigured cards use specific no-key explanations and keep one status next step", func(t *testing.T) {
		next := "请配置页面连接，或设置 MAGPIE_BASE_URL 环境变量。"
		view := MagpiePageView{
			Status: MagpieStatusView{
				State: MagpieStateUnconfigured, Label: "未配置 Magpie", NextStep: next,
			},
		}
		html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
		status := magpieStatusBodyFragment(t, html)
		if got := strings.Count(status, "下一步："); got != 1 {
			t.Errorf("unconfigured status area rendered %d 下一步 prefixes, want 1:\n%s", got, status)
		}
		for _, want := range []string{
			`<p class="muted">下一步：` + next + `</p>`,
			`<div class="card"><p class="muted">配置密钥后才能查询用量与额度。</p></div>`,
			`<p class="muted">配置密钥后才能显示模型目录。</p>`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("unconfigured page missing %q:\n%s", want, html)
			}
		}
		if strings.Contains(html, "还没有配置 Magpie 密钥") {
			t.Errorf("unconfigured page still repeats the no-key how-to copy:\n%s", html)
		}
	})

	t.Run("empty view hides status body and reports no status content", func(t *testing.T) {
		if (MagpiePageView{}).HasStatusContent() {
			t.Fatal("empty MagpiePageView reported status content")
		}
		html := executeTestPage(t, "magpie", magpiePageData{View: MagpiePageView{}, CSRF: "csrf"})
		if !strings.Contains(html, `<div id="magpie-status-body" data-status-state="" data-startup-render-status="" hidden></div>`) {
			t.Errorf("empty view did not hide the status body:\n%s", html)
		}
	})
}

func TestMagpieGatewayVersionShowsQueryFailure(t *testing.T) {
	failure := &FailureInfo{Class: "服务端错误", Reason: "Magpie 网关返回了服务端错误。", NextStep: "请稍后重试。"}
	status := MagpieStatusView{State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited}

	failed := MagpiePageView{KeyConfigured: true, Status: status, QueryFailure: failure}
	failedHTML := executeTestPage(t, "magpie", magpiePageData{View: failed, CSRF: "csrf"})
	for _, want := range []string{
		`<b id="magpie-gateway-version">查询失败</b>`,
		`<div class="magpie-gateway-version-src" hidden>查询失败</div>`,
		`<div class="error card" role="alert">`,
		`<button type="button" class="btn sm" data-magpie-retry="query">重试</button>`,
	} {
		if !strings.Contains(failedHTML, want) {
			t.Errorf("query failure page missing %q:\n%s", want, failedHTML)
		}
	}
	if strings.Contains(failedHTML, `id="magpie-gateway-version">尚未查询</b>`) || strings.Contains(failedHTML, `magpie-gateway-version-src" hidden>尚未查询</div>`) {
		t.Errorf("query failure page still rendered 尚未查询:\n%s", failedHTML)
	}

	neverQueried := MagpiePageView{KeyConfigured: true, Status: status}
	neverHTML := executeTestPage(t, "magpie", magpiePageData{View: neverQueried, CSRF: "csrf"})
	for _, want := range []string{
		`<b id="magpie-gateway-version">尚未查询</b>`,
		`<div class="magpie-gateway-version-src" hidden>尚未查询</div>`,
	} {
		if !strings.Contains(neverHTML, want) {
			t.Errorf("never-queried page missing %q:\n%s", want, neverHTML)
		}
	}

	queried := MagpiePageView{
		KeyConfigured: true,
		Status:        status,
		Query: &MagpieQueryView{
			Name: "示***", At: "2026-12-23 16:32 UTC+8", Status: "查询成功", Version: "v1.2",
		},
	}
	queriedHTML := executeTestPage(t, "magpie", magpiePageData{View: queried, CSRF: "csrf"})
	for _, want := range []string{
		`<b id="magpie-gateway-version">v1.2</b>`,
		`<div class="magpie-gateway-version-src" hidden>v1.2</div>`,
	} {
		if !strings.Contains(queriedHTML, want) {
			t.Errorf("queried page missing %q:\n%s", want, queriedHTML)
		}
	}
}

func TestMagpieReadOnlyTagRendersOnlyInStatusAreaAndUsageNote(t *testing.T) {
	view := MagpiePageView{
		KeyConfigured: true,
		Status:        MagpieStatusView{State: MagpieStateTakeover, Label: "已接管", Mode: ConnectionModeTakeover},
		Query: &MagpieQueryView{
			Name: "示***", At: "2026-12-23 16:32 UTC+8", Status: "查询成功", Version: "v1.2", ReadOnly: true,
		},
		ReadOnlyTag:  MagpieReadOnlyTag,
		ReadOnlyNote: MagpieReadOnlyNote,
	}
	html := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
	start := strings.Index(html, `id="magpie-title-line">`)
	if start < 0 {
		t.Fatalf("magpie page missing title row:\n%s", html)
	}
	title := html[start:]
	if end := strings.Index(title, `</p>`); end >= 0 {
		title = title[:end]
	}
	if !strings.Contains(title, `密钥「示***」`) {
		t.Errorf("title row missing key name: %q", title)
	}
	if strings.Contains(title, MagpieReadOnlyTag) || strings.Contains(title, `class="tag"`) {
		t.Errorf("title row repeated readonly tag: %q", title)
	}
	status := magpieStatusBodyFragment(t, html)
	if !strings.Contains(status, `<p><span class="tag">`+MagpieReadOnlyTag+`</span></p>`) {
		t.Errorf("status area missing readonly tag:\n%s", status)
	}
	queryStart := strings.Index(html, `id="magpie-query-result"`)
	if queryStart < 0 || !strings.Contains(html[queryStart:], MagpieReadOnlyNote) {
		t.Errorf("usage area missing readonly note:\n%s", html)
	}
}

func TestMagpieTableAndRetryStyles(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.css"))
	if err != nil {
		t.Fatal(err)
	}
	css := string(raw)
	for _, want := range []string{
		`body:not(.login-body){overflow:hidden}`,
		`.shell{display:grid;grid-template-columns:232px minmax(0,1fr);grid-template-rows:minmax(0,1fr);height:100%;overflow:hidden}`,
		`.topbar{grid-column:1;grid-row:1;display:flex;flex-direction:column;min-height:0;overflow-x:hidden;overflow-y:auto;background:var(--srf);border-right:1px solid var(--ln)}`,
		`.brand{min-width:0;padding:14px 12px}`,
		`.brand-name{min-width:0;overflow:hidden;text-overflow:ellipsis}`,
		`.main{grid-column:2;grid-row:1;min-height:0;overflow:auto;padding:28px 32px;display:flex;flex-direction:column}`,
		`@media(min-width:1101px) and (max-width:1339px)`,
		`.magpie-usage .tbl{font-size:13px}`,
		`.magpie-usage .tbl th,.magpie-usage .tbl td{padding-left:6px;padding-right:6px}`,
		`.magpie-usage .tbl th:first-child,.magpie-usage .tbl td:first-child{padding-left:0}`,
		`.magpie-usage .tbl th:last-child,.magpie-usage .tbl td:last-child{padding-right:0}`,
		`.magpie-usage > .table-wrap:first-of-type td{white-space:nowrap;overflow-wrap:normal}`,
		`.magpie-usage .tbl td.num{white-space:nowrap;font-variant-numeric:tabular-nums}`,
		`.magpie-more{display:flex;flex-direction:column;gap:14px;min-width:0}`,
		`.magpie-more-block{display:flex;flex-direction:column;gap:10px;min-width:0}`,
		`.magpie-more-block + .magpie-more-block{border-top:1px solid var(--ln);padding-top:14px}`,
		`.magpie-usage > .table-wrap:first-of-type td:first-child{white-space:nowrap}`,
		`.magpie-usage-breakdown th,.magpie-usage-breakdown td{white-space:nowrap}`,
		`.magpie-usage-breakdown tbody th{font-size:13px;color:var(--tx2)}`,
		`.tbl tbody tr:last-child th{border-bottom:0}`,
		`.table-wrap::-webkit-scrollbar{height:8px}`,
		`.table-wrap::-webkit-scrollbar-track{background:transparent}`,
		`.table-wrap::-webkit-scrollbar-thumb{background:rgba(95,107,122,.38);border-radius:999px}`,
		`.table-wrap::-webkit-scrollbar-thumb:hover{background:rgba(95,107,122,.6)}`,
		`.error.card > .btn{align-self:flex-start}`,
		`.siderow{display:flex;align-items:center;justify-content:space-between;gap:10px}`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing style rule %q", want)
		}
	}
}

func TestRecoveryBannerBodyCombinesBlockedReasonsAndActions(t *testing.T) {
	genericAction := "请修复运行标记/状态存储，或恢复备份后重启服务。"
	stateAction := "请从备份恢复状态主密钥或状态快照后重启服务。"
	lockAction := "请等待另一个入口结束后重启服务。"
	profileAction := "核对 profile；若恢复记录仍在，核对后删除，再重启。请同时核对 ~/.multica/profiles/main/config.json 的内容与权限；恢复记录路径：~/.multica/web-runtime/profile.recovery。"
	cases := []struct {
		name       string
		err        error
		lockErr    error
		wantReason string
		action     string
	}{
		{name: "lock busy", lockErr: ErrRuntimeLockBusy, wantReason: "另一个入口持有运行锁", action: lockAction},
		{name: "profile recovery", err: ErrRuntimeProfileRecovery, wantReason: "profile 需要人工核对", action: profileAction},
		{name: "marker corrupt", err: ErrRuntimeMarkerCorrupt, wantReason: "运行标记损坏", action: genericAction},
		{name: "transition pending", err: ErrRuntimeTransitionPending, wantReason: "模式切换尚未完成", action: genericAction},
		{name: "state mismatch", err: ErrRuntimeStateMismatch, wantReason: "运行标记与状态不一致", action: genericAction},
		{name: "state unavailable", err: ErrStateUnavailable, wantReason: "状态存储只读", action: stateAction},
		{name: "state key", err: ErrStateKey, wantReason: "状态存储只读", action: stateAction},
		{name: "state decrypt", err: ErrStateDecrypt, wantReason: "状态存储只读", action: stateAction},
		{name: "state corrupt", err: ErrStateCorrupt, wantReason: "状态存储只读", action: stateAction},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason := runtimeBlockedMessage(tc.err, tc.lockErr)
			if reason != tc.wantReason {
				t.Fatalf("runtimeBlockedMessage = %q, want %q", reason, tc.wantReason)
			}
			want := tc.wantReason + "。" + tc.action
			if got := recoveryBannerBody(reason, tc.action); got != want {
				t.Errorf("recoveryBannerBody = %q, want %q", got, want)
			}
			if strings.Contains(want, "。。") || !strings.HasSuffix(want, "。") {
				t.Fatalf("expected combined copy has bad punctuation: %q", want)
			}
		})
	}
	if got := recoveryBannerBody("运行标记损坏", "请修复运行标记后重启服务"); got != "运行标记损坏。请修复运行标记后重启服务。" {
		t.Errorf("recoveryBannerBody missing action period = %q", got)
	}
	if got := recoveryBannerBody("运行标记损坏。", "请修复运行标记后重启服务。"); got != "运行标记损坏。请修复运行标记后重启服务。" {
		t.Errorf("recoveryBannerBody duplicated reason period = %q", got)
	}

	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	for _, tc := range cases {
		if tc.err == nil {
			continue
		}
		view := MulticaPageView{
			Profile: "main",
			Status: MulticaStatusView{
				State: MulticaStateRecovery, Label: "需人工恢复", ManualRecovery: true,
				BlockedReason: tc.wantReason, RecoveryAction: tc.action,
			},
		}
		want := tc.wantReason + "。" + tc.action
		if got := view.RecoveryBannerBody(); got != want {
			t.Errorf("%s RecoveryBannerBody = %q, want %q", tc.name, got, want)
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if !strings.Contains(html, "<strong>需人工恢复</strong><span>"+want+"</span>") {
			t.Errorf("%s manual recovery banner missing exact copy:\n%s", tc.name, html)
		}
		if strings.Contains(html, "。。") {
			t.Errorf("%s manual recovery banner doubled period:\n%s", tc.name, html)
		}
		magpie := MagpiePageView{Status: MagpieStatusView{ManualRecovery: true, BlockedReason: tc.wantReason, RecoveryAction: tc.action}}
		if got := magpie.StatusBannerBody(); got != want {
			t.Errorf("%s Magpie StatusBannerBody = %q, want %q", tc.name, got, want)
		}
	}
}

func TestMagpieLockBannerBodyUsesNewCopy(t *testing.T) {
	want := "当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。"
	for _, tc := range []struct {
		name string
		view MagpiePageView
	}{
		{name: "runtime message", view: MagpiePageView{Status: MagpieStatusView{State: MagpieStateInherited, Label: "使用环境配置", LockHeld: true, LockMessage: "另一个入口持有运行锁；" + want}}},
		{name: "empty fallback", view: MagpiePageView{Status: MagpieStatusView{State: MagpieStateInherited, Label: "使用环境配置", LockHeld: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.view.StatusBannerBody(); got != want {
				t.Fatalf("StatusBannerBody = %q, want %q", got, want)
			}
			html := executeTestPage(t, "magpie", magpiePageData{View: tc.view, CSRF: "csrf"})
			if !strings.Contains(html, "<strong>另一个入口持有运行锁</strong><span>"+want+"</span>") {
				t.Fatalf("Magpie lock banner missing exact copy:\n%s", html)
			}
		})
	}
}

func TestMagpieClaudeStartupHintHiddenUnderBanners(t *testing.T) {
	hint := "启动时的自动配置没有写入 Claude 的密钥"
	status := MagpieStatusView{State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited}
	base := MagpiePageView{
		KeyConfigured:        true,
		Status:               status,
		ClaudeStartupSkipped: true,
		ClaudeStartupText:    MagpieClaudeStartupSkipText,
		ClaudeStartupPrefix:  MagpieClaudeStartupSkipPrefix,
		ClaudeStartupSuffix:  MagpieClaudeStartupSkipSuffix,
	}
	if !base.ShowClaudeStartupHint() {
		t.Fatal("Claude startup hint hidden without a banner")
	}
	if !base.HasStatusContent() {
		t.Fatal("Claude startup hint alone did not count as status content")
	}
	html := executeTestPage(t, "magpie", magpiePageData{View: base, CSRF: "csrf"})
	if !strings.Contains(html, hint) || !strings.Contains(html, `<div class="warn">`) {
		t.Errorf("inherited page without banner dropped the Claude startup hint:\n%s", html)
	}

	cases := map[string]MagpieStatusView{
		"manual recovery": {
			State: MagpieStateRecovery, Label: "需人工恢复", Mode: ConnectionModeInherited,
			ManualRecovery: true, BlockedReason: "运行标记损坏", RecoveryAction: "请修复运行标记后重启服务。",
		},
		"lock held": {
			State: MagpieStateInherited, Label: "使用环境配置", Mode: ConnectionModeInherited,
			LockHeld: true, LockMessage: "另一个入口持有运行锁；当前页面只读，不会修改 Magpie 连接。请等待另一个入口结束后重启服务。",
		},
	}
	for name, bannerStatus := range cases {
		t.Run(name, func(t *testing.T) {
			view := base
			view.Status = bannerStatus
			if view.ShowClaudeStartupHint() {
				t.Fatal("Claude startup hint shown while a read-only banner is present")
			}
			if !view.HasStatusContent() {
				t.Fatal("banner state lost its status content")
			}
			page := executeTestPage(t, "magpie", magpiePageData{View: view, CSRF: "csrf"})
			if strings.Contains(page, hint) {
				t.Errorf("banner page repeated the Claude startup hint:\n%s", page)
			}
			if !strings.Contains(page, "<strong>"+view.StatusBannerTitle()+"</strong>") {
				t.Errorf("banner page missing its banner title:\n%s", page)
			}
		})
	}
}
