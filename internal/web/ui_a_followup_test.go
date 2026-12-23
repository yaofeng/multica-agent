package web

import (
	"bytes"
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
			LockMessage: "另一个入口持有运行锁；当前不会登录、不会启动 daemon、不会修改凭据。",
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`class="hero banner" data-status-state="need_login" role="alert"`,
			"<strong>另一个入口持有运行锁</strong>",
			"<span>当前不会登录、不会启动 daemon、不会修改凭据。</span>",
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
			"工作区</dt><dd>2</dd>",
			"版本</dt><dd>0.17.1</dd>",
			"设备</dt><dd>dev-test</dd>",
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
		`<div class="side" id="magpie-top-models" hidden>`,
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
		`<div class="side" id="magpie-top-models">`,
		`<li><code>m1</code></li>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("queried Magpie page missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, `<small>未知</small>`) {
		t.Errorf("queried Magpie page rendered unknown key model label:\n%s", html)
	}
}
