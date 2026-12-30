package web

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMulticaOverviewRendersInfoBlocksAndWorkspaces(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	view := singleCardBaseView()
	view.Status = MulticaStatusView{State: MulticaStateRunning, Label: "运行中", Mode: ConnectionModeTakeover, VersionVerified: true}
	view.Workspaces = WorkspaceView{
		Current: "ws-main", Default: "ws-main", Source: "默认工作区", Available: true, Queried: true,
		Options: []WorkspaceOption{
			{Value: "ws-main", Name: "主空间"},
			{Value: "ws-other", Name: "其他空间"},
		},
	}
	html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
	for _, want := range []string{
		`id="multica-overview"`, `id="overview-cli"`, `id="overview-connection"`,
		`id="overview-runtime"`, `id="overview-workspaces"`,
		`<h3 class="overview-title"><svg class="ico"><use href="#i-terminal"/></svg>CLI 信息</h3>`,
		`<h3 class="overview-title"><svg class="ico"><use href="#i-server"/></svg>生效连接</h3>`,
		`<h3 class="overview-title"><svg class="ico"><use href="#i-cpu"/></svg>运行与设备</h3>`,
		`<h3 class="overview-title"><svg class="ico"><use href="#i-box"/></svg>工作区</h3>`,
		`id="overview-cli-version"><code>0.17.1</code>`,
		`id="overview-cli-path"><code class="overview-path" title="/usr/local/bin/multica">/usr/local/bin/multica</code>`,
		`id="overview-cli-verify"><span class="badge ok">已验证</span>`,
		`id="overview-profile"><code>main</code>`,
		`id="overview-source">Web 管理</dd>`,
		`id="overview-target"><code class="overview-path" title="https://saved.example">https://saved.example</code>`,
		`id="overview-pat">已配置 <span class="overview-meta overview-ellipsis" id="overview-credential" title="凭据版本 v2">凭据版本 v2</span>`,
		`id="overview-daemon"><span class="overview-status"><i class="led ok"></i>运行中</span>`,
		`id="overview-mode">Web 接管</dd>`,
		`id="overview-device"`,
		`id="device-name-view"`,
		`id="overview-device-name">dev-test</span>`,
		`id="device-name-edit" class="btn device-edit-btn" aria-label="编辑设备名称" title="编辑设备名称">`,
		`id="device-name-form" class="device-name-form" data-current="dev-test" hidden autocomplete="off"`,
		`id="device-name-input" class="field-input device-name-input" type="text" maxlength="64" value="dev-test"`,
		`<span class="overview-meta overview-ellipsis" id="overview-device-id" title="设备 ID：device-123">ID <code>device-123</code></span>`,
		`id="overview-registered-workspaces">3 个`,
		`id="workspace-current"><code title="ws-main">ws-main</code> · 主空间<span class="overview-meta">默认工作区</span>`,
		`id="workspace-count">2 个`,
		`id="workspace-pills"`,
		`title="主空间 · ws-main"`,
		`<span class="ws-name">主空间</span><code class="ws-value">ws-main</code><span class="ws-tag">默认 · 当前</span>`,
		`title="其他空间 · ws-other"`,
		`<span class="ws-name">其他空间</span><code class="ws-value">ws-other</code>`,
		`id="workspace-select"`,
		`value="ws-main" selected`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("overview render missing %q:\n%s", want, html)
		}
	}
	if strings.Contains(html, `<span class="ws-name">其他空间</span><code class="ws-value">ws-other</code><span class="ws-tag">`) {
		t.Errorf("non-selected workspace was incorrectly marked:\n%s", html)
	}
	if strings.Contains(html, "<dt>凭据版本</dt>") {
		t.Errorf("details still duplicated credential version row:\n%s", html)
	}
	if strings.Contains(html, `id="workspace-row" class="workspace-row"`) {
		t.Errorf("workspace selector markup unexpectedly changed")
	}
}

func TestMulticaOverviewEdgeStatesAndPlaceholders(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)

	t.Run("inherited active external source", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Label: "运行中", Mode: ConnectionModeInherited, VersionVerified: true}
		view.Saved = MulticaSavedView{Source: "无", Credential: "未配置"}
		view.ServerRoot = "https://inherited.example"
		view.Effective = MulticaEffectiveView{
			Active: true, Source: "profile 已有登录", SourceKey: "profile",
			Target: "https://inherited.example", Profile: "main",
		}
		view.Workspaces = WorkspaceView{
			Current: "ws-inherited", Source: "自动选择", Queried: true,
			Options: []WorkspaceOption{{Value: "ws-inherited", Name: "继承空间"}},
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="overview-source">继承外部配置<span class="overview-meta overview-ellipsis" title="profile 已有登录">profile 已有登录</span>`,
			`id="overview-target"><code class="overview-path" title="https://inherited.example">https://inherited.example</code>`,
			`id="overview-pat">已配置 <span class="overview-meta overview-ellipsis" id="overview-credential" title="profile 已有登录">profile 已有登录</span>`,
			`id="overview-mode">继承外部配置</dd>`,
			`<span class="ws-name">继承空间</span><code class="ws-value">ws-inherited</code><span class="ws-tag">当前</span>`,
			`id="inherited-guidance"`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("inherited overview missing %q:\n%s", want, html)
			}
		}
	})

	t.Run("inherited without external credential", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeInherited, VersionVerified: true}
		view.Saved = MulticaSavedView{Source: "无", Credential: "未配置"}
		view.ServerRoot = "https://inherited.example"
		view.Effective = MulticaEffectiveView{Profile: "main", Source: "无", SourceKey: "none"}
		view.Daemon = DaemonStatusView{Running: false, Label: "未运行"}
		view.Workspaces = WorkspaceView{Queried: true}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="overview-source">继承外部配置<span class="overview-meta overview-ellipsis" title="未检测到可用凭据">未检测到可用凭据</span>`,
			`id="overview-target"><code class="overview-path" title="https://inherited.example">https://inherited.example</code>`,
			`id="overview-pat">未配置</dd>`,
			`id="overview-daemon"><span class="overview-status"><i class="led warn"></i>未运行</span>`,
			`id="overview-device-name"><span class="muted">—</span></span>`,
			`id="overview-registered-workspaces"><span class="muted">—</span>`,
			`id="workspace-overview-empty">暂无可访问的工作区。`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("inherited empty overview missing %q:\n%s", want, html)
			}
		}
	})

	t.Run("fresh unlogged state and missing cli", func(t *testing.T) {
		view := singleCardBaseView()
		view.Status = MulticaStatusView{State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeTakeover, VersionVerified: false}
		view.Saved = MulticaSavedView{Profile: "main", Source: "无", Credential: "未配置"}
		view.Effective = MulticaEffectiveView{Profile: "main", Source: "无", SourceKey: "none"}
		view.Version = VersionGate{Verified: false, Reason: "CLI 缺失，无法确认版本。", Note: VerifiedMulticaCLIVersionsNote}
		view.ServerRoot = ""
		view.Daemon = DaemonStatusView{Running: false, Label: "未运行"}
		view.Workspaces = WorkspaceView{}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="overview-cli-version"><span class="muted">—</span>`,
			`id="overview-cli-path"><span class="overview-path muted" title="未找到 Multica CLI 可执行文件">未找到</span>`,
			`id="overview-cli-verify"><span class="badge warn" title="CLI 缺失，无法确认版本。">未验证</span>`,
			`id="overview-source">未配置</dd>`,
			`id="overview-target"><span class="muted">未配置</span>`,
			`id="overview-pat">未配置</dd>`,
			`id="workspace-current"><span class="muted">未设置</span>`,
			`id="workspace-count"><span class="muted">—</span>`,
			`id="workspace-overview-empty">尚未查询到工作区。`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("unlogged overview missing %q:\n%s", want, html)
			}
		}
	})

	t.Run("workspace query failure", func(t *testing.T) {
		view := baseOverviewView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Mode: ConnectionModeTakeover, VersionVerified: true}
		view.Workspaces = WorkspaceView{Queried: true, Message: "工作区查询失败，请重试。"}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`id="workspace-overview-empty">工作区查询失败，可点击「重新查询」重试。`,
			`id="workspace-message" role="alert">工作区查询失败，请重试。</div>`,
			`id="workspace-query" class="btn sm" >重新查询</button>`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("workspace failure overview missing %q:\n%s", want, html)
			}
		}
	})

	t.Run("readonly overview uses placeholders without controls enabled", func(t *testing.T) {
		view := baseOverviewView()
		view.Status = MulticaStatusView{
			State: MulticaStateNeedLogin, Label: "待登录", Mode: ConnectionModeTakeover, VersionVerified: true,
			LockHeld: true, LockMessage: "另一个入口持有运行锁；当前页面只读。",
		}
		view.Saved = MulticaSavedView{Profile: "main", Source: "无", Credential: "未配置"}
		view.Effective = MulticaEffectiveView{Profile: "main", Source: "无", SourceKey: "none"}
		view.ServerRoot = ""
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		if !strings.Contains(html, `id="overview-target"><span class="muted">—</span>`) {
			t.Errorf("readonly overview target placeholder missing:\n%s", html)
		}
		if strings.Contains(html, `id="workspace-select" class="field-input" >`) {
			t.Errorf("readonly workspace select was not disabled:\n%s", html)
		}
	})

	t.Run("default and current tags are distinct when values differ", func(t *testing.T) {
		view := baseOverviewView()
		view.Status = MulticaStatusView{State: MulticaStateRunning, Mode: ConnectionModeTakeover, VersionVerified: true}
		view.Workspaces = WorkspaceView{
			Current: "ws-current", Default: "ws-default", Source: "自动选择", Queried: true,
			Options: []WorkspaceOption{{Value: "ws-default", Name: "默认空间"}, {Value: "ws-current", Name: "当前空间"}},
		}
		html := executeTestPage(t, "multica", multicaPageData{View: view, CSRF: "csrf", Now: now})
		for _, want := range []string{
			`<span class="ws-name">默认空间</span><code class="ws-value">ws-default</code><span class="ws-tag">默认</span>`,
			`<span class="ws-name">当前空间</span><code class="ws-value">ws-current</code><span class="ws-tag">当前</span>`,
		} {
			if !strings.Contains(html, want) {
				t.Errorf("distinct workspace tags missing %q:\n%s", want, html)
			}
		}
	})
}

func baseOverviewView() MulticaPageView {
	view := singleCardBaseView()
	view.Workspaces = WorkspaceView{Queried: true}
	return view
}

func TestMulticaVersionGateReportsExecutablePath(t *testing.T) {
	env := newTestEnv(t)
	t.Run("explicit path", func(t *testing.T) {
		cfg := env.cfg.withDefaults()
		cfg.MulticaCLI = "/opt/multica/bin/multica"
		cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
			return []byte("multica 0.17.1\n"), nil
		}
		gate := probeMulticaVersion(cfg)
		if !gate.Verified || gate.Version != "0.17.1" || gate.Path != "/opt/multica/bin/multica" {
			t.Fatalf("gate = %+v", gate)
		}
	})

	t.Run("resolved command name", func(t *testing.T) {
		cfg := env.cfg.withDefaults()
		cfg.MulticaCLI = "multica"
		cfg.LookPath = func(name string) (string, error) {
			if name == "multica" {
				return "/usr/local/bin/multica", nil
			}
			return "", errors.New("not found")
		}
		cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
			return []byte("multica 0.17.1\n"), nil
		}
		gate := probeMulticaVersion(cfg)
		if gate.Path != "/usr/local/bin/multica" || !gate.Verified {
			t.Fatalf("gate = %+v", gate)
		}
	})

	t.Run("missing cli leaves path empty", func(t *testing.T) {
		for _, configured := range []string{"", "multica"} {
			cfg := env.cfg.withDefaults()
			cfg.MulticaCLI = configured
			cfg.LookPath = func(string) (string, error) { return "", errors.New("not found") }
			cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
				t.Fatal("RunCommand called for missing CLI")
				return nil, nil
			}
			gate := probeMulticaVersion(cfg)
			if gate.Verified || gate.Path != "" || !strings.Contains(gate.Reason, "CLI 缺失") {
				t.Fatalf("configured %q gate = %+v", configured, gate)
			}
		}
	})
}

func TestMulticaPageViewInheritedServerRootAndActiveSource(t *testing.T) {
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.ServerURL = "https://inherited.example"
		env.cfg.Env = func(name string) string {
			if name == "MULTICA_TOKEN" {
				return "inherited-pat"
			}
			return ""
		}
	})
	view := srv.runtime.buildPageViewWithOptions(true, false)
	if view.Status.Mode != ConnectionModeInherited || !view.Effective.Active || view.Effective.SourceKey != "env" {
		t.Fatalf("inherited view mode/effective = %+v / %+v", view.Status, view.Effective)
	}
	if view.ServerRoot != "https://inherited.example:443/" || view.Effective.Target != "https://inherited.example:443/" {
		t.Fatalf("inherited server root/effective target = %q / %q", view.ServerRoot, view.Effective.Target)
	}
	if view.OverviewSource() != "继承外部配置" || view.OverviewServerRoot() != "https://inherited.example:443/" {
		t.Fatalf("overview source/root = %q / %q", view.OverviewSource(), view.OverviewServerRoot())
	}
	if view.OverviewPATStatus() != "已配置" || view.OverviewCredentialSummary() != "MULTICA_TOKEN" {
		t.Fatalf("overview pat/credential = %q / %q", view.OverviewPATStatus(), view.OverviewCredentialSummary())
	}
}

func TestDaemonStatusDeviceIDAllowlistAndSanitization(t *testing.T) {
	if got := sanitizeDeviceID("device-123"); got != "device-123" {
		t.Fatalf("sanitizeDeviceID(valid) = %q", got)
	}
	for _, bad := range []string{"bad id", "bad<id>", "bad\nid", strings.Repeat("a", 81)} {
		if got := sanitizeDeviceID(bad); got != "" {
			t.Errorf("sanitizeDeviceID(%q) = %q, want empty", bad, got)
		}
	}

	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := "#!/bin/sh\necho '{\"status\":\"stopped\",\"device_name\":\"dev-test\",\"device_id\":\"device-123\",\"workspace_count\":2}'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	summary, ok := NewDaemonRunner(cfg).queryStatus(ConnectionModeInherited, CredentialTarget{})
	if !ok || summary.DeviceID != "device-123" {
		t.Fatalf("summary device id = %+v ok=%v", summary, ok)
	}

	unsafeBody := "#!/bin/sh\necho '{\"status\":\"stopped\",\"device_id\":\"secret marker with spaces\"}'\n"
	if err := os.WriteFile(script, []byte(unsafeBody), 0o755); err != nil {
		t.Fatal(err)
	}
	summary, ok = NewDaemonRunner(cfg).queryStatus(ConnectionModeInherited, CredentialTarget{})
	if !ok || summary.DeviceID != "" {
		t.Fatalf("unsafe device id accepted: %+v ok=%v", summary, ok)
	}
}

func TestMulticaOverviewStylesAreResponsive(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.css"))
	if err != nil {
		t.Fatal(err)
	}
	css := string(raw)
	for _, want := range []string{
		`.multica-overview{display:grid;grid-template-columns:repeat(3,minmax(0,1fr))`,
		`.overview-block{display:flex;flex-direction:column`,
		`.overview-path{display:block;max-width:100%;overflow:hidden;text-overflow:ellipsis;white-space:nowrap`,
		`.overview-kv.overview-kv-split{grid-template-columns:repeat(2,minmax(0,1fr))`,
		`@media(min-width:1101px) and (max-width:1339px)`,
		`@media(max-width:1100px)`,
		`@media(max-width:760px)`,
		`@media(max-width:520px)`,
		`.workspace-control .workspace-row .field{min-width:0;flex-basis:100%}`,
		`.magpie-limits .muted .nowrap{white-space:normal}`,
		`.multica-overview{grid-template-columns:repeat(2,minmax(0,1fr))}`,
		`.multica-overview{grid-template-columns:minmax(0,1fr)}`,
	} {
		if !strings.Contains(css, want) {
			t.Errorf("app.css missing overview style marker %q", want)
		}
	}
}
