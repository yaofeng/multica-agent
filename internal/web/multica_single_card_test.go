package web

import (
	"strings"
	"testing"
	"time"
)

func singleCardBaseView() MulticaPageView {
	return MulticaPageView{
		Profile: "main",
		Saved: MulticaSavedView{
			Configured: true, Source: "Web 管理 · 重建后保留", Target: "https://saved.example",
			Profile: "main", Credential: "已配置", CredentialVersion: 2,
		},
		Effective: MulticaEffectiveView{
			Active: true, Source: "Web 管理 · 重建后保留", SourceKey: "web",
			Target: "https://saved.example", Profile: "main", CredentialVersion: 2,
		},
		SourcesView: map[string]string{
			"profile_login": "已配置", "env_token": "未配置",
			"secret_file_label": "挂载 PAT", "secret_file": "未配置",
		},
		Version: VersionGate{Verified: true, Version: "0.17.1", Path: "/usr/local/bin/multica"},
		Daemon:  DaemonStatusView{Running: true, Label: "运行中", Version: "0.17.1", Device: "dev-test", DeviceID: "device-123", Workspaces: 3},
	}
}

func TestMulticaSingleCardPrimaryActionSelection(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		mutate     func(*MulticaPageView)
		wantStart  bool
		wantLogin  bool
		wantEdit   bool
		wantMarkup string
	}{
		{
			name: "stopped service emphasizes start",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateStopped, Label: "已停止", Mode: ConnectionModeTakeover, VersionVerified: true}
				v.Daemon.Running = false
			},
			wantStart:  true,
			wantMarkup: `id="daemon-start" class="btn primary"`,
		},
		{
			name: "saved connection without effective login emphasizes login",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeTakeover, VersionVerified: true}
				v.Effective = MulticaEffectiveView{Source: "无", SourceKey: "none"}
				v.Daemon.Running = false
			},
			wantLogin:  true,
			wantMarkup: `id="open-login-primary" class="btn primary"`,
		},
		{
			name: "first entry inherited without effective login emphasizes edit connection",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeInherited, VersionVerified: true}
				v.Saved = MulticaSavedView{Source: "无", Credential: "未配置"}
				v.Effective = MulticaEffectiveView{Source: "无", SourceKey: "none"}
				v.Daemon.Running = false
			},
			wantEdit:   true,
			wantMarkup: `id="open-multica-edit" class="btn primary"`,
		},
		{
			name: "takeover without saved connection or effective login emphasizes edit connection",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeTakeover, VersionVerified: true}
				v.Saved = MulticaSavedView{Source: "无", Credential: "未配置"}
				v.Effective = MulticaEffectiveView{Source: "无", SourceKey: "none"}
				v.Daemon.Running = false
			},
			wantEdit:   true,
			wantMarkup: `id="open-multica-edit" class="btn primary"`,
		},
		{
			name: "running service emphasizes edit connection",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateRunning, Label: "运行中", Mode: ConnectionModeTakeover, VersionVerified: true}
			},
			wantEdit:   true,
			wantMarkup: `id="open-multica-edit" class="btn primary"`,
		},
		{
			name: "saved mismatch while old login active emphasizes login not start",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeTakeover, VersionVerified: true}
				v.Saved.Target = "https://new.example"
				v.Saved.CredentialVersion = 3
				v.Effective.Target = "https://old.example"
				v.Effective.CredentialVersion = 2
			},
			wantLogin:  true,
			wantMarkup: `id="open-login-primary" class="btn primary"`,
		},
		{
			name: "need restart offers restart effective entry",
			mutate: func(v *MulticaPageView) {
				v.Status = MulticaStatusView{State: MulticaStateRestart, Label: "待重启", Mode: ConnectionModeTakeover, VersionVerified: true}
			},
			wantEdit:   true,
			wantMarkup: `id="restart-effective"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view := singleCardBaseView()
			tc.mutate(&view)
			if got := view.ShowStartService(); got != tc.wantStart {
				t.Errorf("ShowStartService = %v, want %v", got, tc.wantStart)
			}
			if got := view.ShowLoginPrimary(); got != tc.wantLogin {
				t.Errorf("ShowLoginPrimary = %v, want %v", got, tc.wantLogin)
			}
			if got := view.ShowEditPrimary(); got != tc.wantEdit {
				t.Errorf("ShowEditPrimary = %v, want %v", got, tc.wantEdit)
			}
			html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
			if !strings.Contains(html, tc.wantMarkup) {
				t.Errorf("rendered page missing %q:\n%s", tc.wantMarkup, html)
			}
			if strings.Contains(html, `id="open-login-primary"`) && view.LoginDisabled() {
				t.Errorf("disabled login was rendered as primary action:\n%s", html)
			}
			if view.LoginDisabled() && !tc.wantLogin && strings.Contains(html, `id="open-login-primary" class="btn primary"`) {
				t.Errorf("unready login rendered as primary action:\n%s", html)
			}
		})
	}

	t.Run("mismatch hint wording", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateNeedLogin, Mode: ConnectionModeTakeover, VersionVerified: true}
		view.Saved.Target = "https://new.example"
		view.Saved.CredentialVersion = 3
		view.Effective.Target = "https://old.example"
		view.Effective.CredentialVersion = 2
		if !view.ShowMismatchHint() || view.MismatchLabel() != "待登录 · 仍使用旧登录" {
			t.Errorf("saved mismatch hint = %v %q", view.ShowMismatchHint(), view.MismatchLabel())
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if !strings.Contains(html, "待登录 · 仍使用旧登录") || strings.Contains(html, `id="restart-effective"`) {
			t.Errorf("saved mismatch hint rendering wrong:\n%s", html)
		}

		// A saved connection with no effective login must not claim an old login
		// is still in use.
		noEffective := view
		noEffective.Effective = MulticaEffectiveView{Source: "无", SourceKey: "none"}
		noEffective.Daemon.Running = false
		if !noEffective.ShowMismatchHint() || noEffective.MismatchLabel() != "待登录" {
			t.Errorf("no-effective-login mismatch label = %q", noEffective.MismatchLabel())
		}
		noEffectiveHTML := executeTestPage(t, "multica", multicaPageData{View: noEffective, CSRF: "csrf", Now: now})
		if !strings.Contains(noEffectiveHTML, `<div class="warn" id="connection-mismatch"><strong>待登录</strong>`) {
			t.Errorf("no-effective-login hint missing plain 待登录:\n%s", noEffectiveHTML)
		}
		if strings.Contains(noEffectiveHTML, "仍使用旧登录") {
			t.Errorf("no-effective-login hint still claimed 仍使用旧登录:\n%s", noEffectiveHTML)
		}

		// An effective old login whose daemon is not running is not "仍使用旧登录".
		stoppedOld := view
		stoppedOld.Daemon.Running = false
		if stoppedOld.MismatchLabel() != "待登录" {
			t.Errorf("stopped daemon mismatch label = %q, want 待登录", stoppedOld.MismatchLabel())
		}

		view.Status.State = MulticaStateRestart
		view.Saved = MulticaSavedView{Source: "无", Credential: "未配置"}
		view.Effective = MulticaEffectiveView{Source: "无", SourceKey: "none"}
		if view.MismatchLabel() != "仍使用旧登录" || !view.ShowRestartEffective() {
			t.Errorf("restart mismatch label = %q", view.MismatchLabel())
		}
		html = executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if !strings.Contains(html, `id="connection-mismatch"`) || !strings.Contains(html, `id="restart-effective"`) {
			t.Errorf("restart mismatch hint/entry missing:\n%s", html)
		}
	})
}

func TestMulticaWorkspaceSelectAndReadOnlyStates(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	t.Run("unique workspace is auto-selected", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Mode: ConnectionModeTakeover, VersionVerified: true}
		view.Workspaces = WorkspaceView{Options: []WorkspaceOption{{Value: "ws-only", Name: "唯一空间"}}}
		if !view.WorkspaceOptionSelected("ws-only") {
			t.Fatal("unique workspace not auto-selected")
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if !strings.Contains(html, `value="ws-only" selected`) {
			t.Errorf("unique workspace option missing selected marker:\n%s", html)
		}
		if !strings.Contains(html, "仅影响 CLI 命令，不限制后台服务注册范围。") {
			t.Error("workspace scope note missing")
		}
	})

	t.Run("multiple workspaces without default keep placeholder", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Mode: ConnectionModeTakeover, VersionVerified: true}
		view.Workspaces = WorkspaceView{Options: []WorkspaceOption{{Value: "ws-1", Name: "一"}, {Value: "ws-2", Name: "二"}}}
		for _, opt := range view.Workspaces.Options {
			if view.WorkspaceOptionSelected(opt.Value) {
				t.Fatalf("multiple workspaces without default preselected %q", opt.Value)
			}
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if strings.Contains(html, `value="ws-1" selected`) || strings.Contains(html, `value="ws-2" selected`) {
			t.Errorf("multiple workspaces rendered selected option:\n%s", html)
		}
		if !strings.Contains(html, `<option value="">未设置（可选）</option>`) {
			t.Error("workspace placeholder missing")
		}
	})

	t.Run("workspace query failure offers requery", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Mode: ConnectionModeTakeover, VersionVerified: true}
		view.Workspaces = WorkspaceView{Message: "工作区查询失败，请重试。"}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if !strings.Contains(html, `id="workspace-query" class="btn sm" >重新查询</button>`) &&
			!strings.Contains(html, `id="workspace-query" class="btn sm">重新查询</button>`) {
			t.Errorf("workspace failure did not render requery button:\n%s", html)
		}
		if !strings.Contains(html, `id="workspace-message" role="alert"`) {
			t.Errorf("workspace failure message missing alert role:\n%s", html)
		}
	})

	t.Run("lock held renders read-only controls with recovery copy", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{
			State: MulticaStateNeedLogin, Mode: ConnectionModeTakeover, VersionVerified: true,
			LockHeld: true, LockMessage: "另一个入口持有运行锁；当前页面只读。",
		}
		if !view.PageReadOnly() || !view.LoginDisabled() {
			t.Fatal("lock held page not read-only/login-disabled")
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="open-multica-edit" class="btn " disabled`,
			`id="daemon-start" class="btn primary" disabled`,
			`id="workspace-query" class="btn sm" disabled`,
			`id="workspace-change" class="btn sm" disabled`,
			`id="login-disabled-reason">当前状态只读，网页登录已禁用；请按上方提示恢复后刷新页面。`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("lock-held render missing %q:\n%s", want, html)
			}
		}
	})

	t.Run("cli unverified disables login with reason", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateNeedLogin, Mode: ConnectionModeTakeover, VersionVerified: false}
		view.Effective = MulticaEffectiveView{Source: "无", SourceKey: "none"}
		view.Version = VersionGate{Verified: false, Reason: "Multica CLI 版本过旧。", Note: "需要 0.17 或更高"}
		if !view.LoginDisabled() || !strings.Contains(view.LoginDisabledReason(), "网页登录已禁用") {
			t.Fatalf("unverified CLI login reason = %q", view.LoginDisabledReason())
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if strings.Contains(html, `id="open-login-primary"`) {
			t.Errorf("unverified CLI rendered a login primary button:\n%s", html)
		}
		if !strings.Contains(html, `id="open-multica-edit" class="btn primary"`) {
			t.Errorf("unverified CLI did not emphasize edit connection:\n%s", html)
		}
		if !strings.Contains(html, `id="open-login" class="menuitem" disabled>重新登录</button>`) {
			t.Errorf("unverified CLI did not disable menu login:\n%s", html)
		}
		if !strings.Contains(html, `id="login-disabled-reason">Multica CLI 版本过旧。（需要 0.17 或更高）；网页登录已禁用，旧入口不受影响。`) {
			t.Errorf("unverified CLI reason missing:\n%s", html)
		}
	})

	t.Run("inherited mode guides to restore or takeover", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Mode: ConnectionModeInherited, VersionVerified: true}
		view.Saved = MulticaSavedView{Source: "无", Credential: "未配置"}
		view.Effective = MulticaEffectiveView{Active: true, Source: "profile 登录", SourceKey: "profile", Target: "https://inherited.example"}
		view.InheritedNote = "已处于继承外部配置模式。"
		if !view.InheritedMode() || !view.LoginDisabled() {
			t.Fatal("inherited mode flags wrong")
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="inherited-guidance"`, `id="inherited-restore"`, `id="inherited-edit"`,
			"恢复外部配置", "Web 接管", "当前为继承外部配置",
		} {
			if !strings.Contains(html, want) {
				t.Errorf("inherited guidance missing %q:\n%s", want, html)
			}
		}
	})
}

func TestMulticaSummaryDetailsAndCleanupEntry(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	view := singleCardBaseView()
	view.Status = MulticaStatusView{State: MulticaStateRunning, Label: "运行中", Mode: ConnectionModeTakeover, VersionVerified: true}
	view.LastLogin = &ResultSummary{At: "2026-12-23T09:35:00Z", Status: "成功", Detail: "登录成功"}
	view.ProfileCleanup = &ProfileCleanupView{Message: "profile 登录清理尚未完成", Profile: "main", Pending: true}
	html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
	for _, want := range []string{
		`地址 <code id="connection-summary-target">https://saved.example</code>`,
		`来源 <span id="connection-summary-source">Web 管理</span>`,
		`PAT <span id="connection-summary-pat">已配置</span>`,
		`id="multica-overview"`, `id="overview-cli"`, `id="overview-connection"`,
		`id="overview-runtime"`, `id="overview-workspaces"`, `id="workspace-overview"`,
		`<summary>技术详情与最近登录</summary>`,
		"凭据来源", "CLI 校验说明", "最近登录",
		`<time title="2026-12-23 09:35:00 UTC" datetime="2026-12-23T09:35:00Z">12-23 09:35</time>`,
		`id="cleanup-card"`, `id="cleanup-retry"`,
		`id="connection-tech-details"`, "保存地址", "生效来源", "受影响文件", "继承来源",
		"daemon 详情", "daemon 版本",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("single card details missing %q:\n%s", want, html)
		}
	}
	for _, unwanted := range []string{`id="cleanup-card"`, "当前生效", "已保存的连接", "登录结果", `id="login-empty"`} {
		if unwanted == `id="cleanup-card"` {
			continue
		}
		if strings.Contains(html, unwanted) {
			t.Errorf("single card still rendered removed markup %q", unwanted)
		}
	}

	view.ProfileCleanup = &ProfileCleanupView{Pending: false}
	clean := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
	if strings.Contains(clean, `id="cleanup-card"`) || strings.Contains(clean, `id="cleanup-retry"`) {
		t.Errorf("cleanup retry rendered when cleanup is not pending:\n%s", clean)
	}

	view.ProfileCleanup = nil
	view.LastLogin = nil
	noLogin := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
	if !strings.Contains(noLogin, "暂无记录") {
		t.Errorf("empty last login row missing fallback:\n%s", noLogin)
	}
}
