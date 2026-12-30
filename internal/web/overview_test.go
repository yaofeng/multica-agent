package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestCollectOverviewFieldsAndOrder(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.DefaultWorkspace = "ws-default"
	env.cfg.StartedAt = env.clock.Now()
	env.clock.Advance(65 * time.Minute)
	overview := CollectOverview(env.cfg)
	if overview.Hostname != "runtime-test-host" || overview.User != "ubuntu" || overview.Workdir != "/workspace" {
		t.Fatalf("host info = %+v", overview)
	}
	if overview.Device != "dev-test" || overview.Profile != "main" || overview.DefaultWorkspace != "ws-default" {
		t.Fatalf("runtime config = %+v", overview)
	}
	if overview.Uptime != "1 小时 5 分" {
		t.Fatalf("uptime = %q", overview.Uptime)
	}
	if overview.UpdatedLabel != "09:35 UTC" {
		t.Fatalf("updated label = %q", overview.UpdatedLabel)
	}
	if _, err := time.Parse(time.RFC3339Nano, overview.GeneratedAt); err != nil {
		t.Fatalf("generated_at: %v", err)
	}
	if len(overview.Mounts) != 5 || overview.TotalMounts != 5 || overview.WritableMounts != 5 {
		t.Fatalf("mount summary = %+v", overview.Mounts)
	}
	wantDisplays := []string{"/workspace", "~/.multica", "/home/ubuntu/.local/share/multica-harness", "~/.dsh", "~/.codex"}
	for i, mount := range overview.Mounts {
		if mount.Display != wantDisplays[i] || !mount.Exists || !mount.Writable || mount.Status != "可写" {
			t.Errorf("mount[%d] = %+v", i, mount)
		}
	}
	if len(overview.CLIs) != 4 {
		t.Fatalf("CLI count = %d", len(overview.CLIs))
	}
	for i, want := range []string{"multica", "claude", "codex", "dsh"} {
		cli := overview.CLIs[i]
		if cli.Name != want || !cli.Available || cli.Status != "可用" || cli.Path != "/usr/local/bin/"+want || cli.Version != "1.0.0-test" {
			t.Errorf("cli[%d] = %+v", i, cli)
		}
	}
}

func TestCollectOverviewMountStatusIsolation(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.AccessCheck = func(path string) error {
		switch filepath.Base(path) {
		case "workspace":
			return nil
		case ".multica":
			return os.ErrNotExist
		case ".dsh":
			return errors.New("permission denied")
		case ".codex":
			return nil
		default:
			return errors.New("read-only")
		}
	}
	overview := CollectOverview(env.cfg)
	want := []struct {
		status   string
		exists   bool
		writable bool
	}{
		{"可写", true, true},
		{"不存在", false, false},
		{"不可写", true, false},
		{"不可写", true, false},
		{"可写", true, true},
	}
	for i, mount := range overview.Mounts {
		if mount.Status != want[i].status || mount.Exists != want[i].exists || mount.Writable != want[i].writable {
			t.Errorf("mount[%d] = %+v, want %+v", i, mount, want[i])
		}
	}
	if overview.WritableMounts != 2 || overview.TotalMounts != 5 {
		t.Fatalf("writable/total = %d/%d", overview.WritableMounts, overview.TotalMounts)
	}
}

func TestCollectOverviewCLIFailureIsolation(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.CLIProbeTimeout = 80 * time.Millisecond
	env.cfg.LookPath = func(name string) (string, error) {
		if name == "claude" {
			return "", errors.New("not found")
		}
		return "/usr/local/bin/" + name, nil
	}
	wantErr := errors.New("exit status 1")
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		switch filepath.Base(name) {
		case "multica":
			return []byte("multica 2.3.4\n"), nil
		case "codex":
			return []byte("boom"), wantErr
		case "dsh":
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return nil, errors.New("unexpected")
	}
	start := time.Now()
	overview := CollectOverview(env.cfg)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("CLI probes did not run concurrently: %v", elapsed)
	}
	if overview.CLIs[0].Name != "multica" || !overview.CLIs[0].Available || overview.CLIs[0].Version != "2.3.4" {
		t.Errorf("multica = %+v", overview.CLIs[0])
	}
	if overview.CLIs[1].Name != "claude" || overview.CLIs[1].Available || overview.CLIs[1].Status != "未安装" || overview.CLIs[1].Version != "未安装" || overview.CLIs[1].Path != "" {
		t.Errorf("claude = %+v", overview.CLIs[1])
	}
	if overview.CLIs[2].Name != "codex" || overview.CLIs[2].Available || overview.CLIs[2].Status != "检测失败" {
		t.Errorf("codex = %+v", overview.CLIs[2])
	}
	if overview.CLIs[3].Name != "dsh" || overview.CLIs[3].Available || overview.CLIs[3].Status != "检测超时" {
		t.Errorf("dsh = %+v", overview.CLIs[3])
	}
	// Even when every CLI fails, the host and mount details are still present.
	if overview.Hostname != "runtime-test-host" || overview.TotalMounts != 5 {
		t.Fatalf("host details lost on CLI failures: %+v", overview)
	}
}

func TestProbeCLIVersionSanitizationAndPanic(t *testing.T) {
	base := newTestEnv(t).cfg
	cases := []struct {
		name       string
		lookErr    error
		output     string
		runErr     error
		panicProbe bool
		timeout    bool
		wantStatus string
		wantAvail  bool
		wantVer    string
	}{
		{"normal", nil, "claude 0.9.0\n", nil, false, false, "可用", true, "0.9.0"},
		{"version keyword", nil, "claude version 0.0.0-stub\n", nil, false, false, "可用", true, "0.0.0-stub"},
		{"suffix parentheses", nil, "claude 2.107.0 (web test stub)\n", nil, false, false, "可用", true, "2.107.0"},
		{"bare semver", nil, "v1.2.3\n", nil, false, false, "可用", true, "1.2.3"},
		{"ansi color stripped", nil, "claude \x1b[31m1.2.3\x1b[0m\nsecond line", nil, false, false, "可用", true, "1.2.3"},
		{"diagnostic first line then version", nil, "SYNTHETIC_SECRET_MARKER_7f3a\nclaude 1.2.4\n", nil, false, false, "可用", true, "1.2.4"},
		{"diagnostic version token before real line", nil, "warning 9.9.9 (update check failed)\nclaude 1.2.4\n", nil, false, false, "可用", true, "1.2.4"},
		{"diagnostic version-like line only", nil, "notice: update 9.9.9 available\n", nil, false, false, "可用", true, "未知"},
		{"tool name line preferred over earlier bare version", nil, "9.9.9 (other component)\nclaude 9.8.7\n", nil, false, false, "可用", true, "9.8.7"},
		{"tool name line with diagnostic word skipped", nil, "error: claude 9.9.9\nclaude 1.2.5\n", nil, false, false, "可用", true, "1.2.5"},
		{"other component version line ignored", nil, "gh version 2.107.0 (web test stub)\n", nil, false, false, "可用", true, "未知"},
		{"unrecognized diagnostic only", nil, "SYNTHETIC_SECRET_MARKER_7f3a\n", nil, false, false, "可用", true, "未知"},
		{"empty output", nil, "  \n", nil, false, false, "可用", true, "未知"},
		{"lookup failure", errors.New("missing"), "", nil, false, false, "未安装", false, "未安装"},
		{"command failure", nil, "partial", errors.New("exit 1"), false, false, "检测失败", false, "未知"},
		{"panic isolated", nil, "", nil, true, false, "检测失败", false, "未知"},
		{"timeout", nil, "", nil, false, true, "检测超时", false, "未知"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.CLIProbeTimeout = 30 * time.Millisecond
			cfg.LookPath = func(string) (string, error) {
				if tc.lookErr != nil {
					return "", tc.lookErr
				}
				return "/bin/tool", nil
			}
			cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
				if tc.panicProbe {
					panic("probe crashed")
				}
				if tc.timeout {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				return []byte(tc.output), tc.runErr
			}
			got := probeCLI(cfg, "claude")
			if got.Status != tc.wantStatus || got.Available != tc.wantAvail || got.Version != tc.wantVer {
				t.Fatalf("probeCLI = %+v, want status=%s avail=%v version=%q", got, tc.wantStatus, tc.wantAvail, tc.wantVer)
			}
		})
	}
	long := strings.Repeat("版", 200) + " tail"
	if got := sanitizeVersion([]byte(long)); len([]rune(got)) != 160 {
		t.Fatalf("long version rune length = %d", len([]rune(got)))
	}
	if got := parseVersion("claude", "claude 1.2.3 "+strings.Repeat("noise ", 100)); got != "1.2.3" {
		t.Fatalf("parseVersion long suffix = %q", got)
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"warning: update check failed for version 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"warning 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"error 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"notice 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"info 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"debug 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"WARN claude 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"error: claude 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"notice: version 9.9.9 available\nclaude 1.2.3\n", "1.2.3"},
		{"debug: claude 9.9.9\nclaude 1.2.3\n", "1.2.3"},
		{"warning: claude 9.9.9\n", ""},
		{"warning 9.9.9\n", ""},
		{"other 0.0.1\nclaude 2.0.0\n", "2.0.0"},
		{"9.9.9 (bare)\nclaude 2.0.0\n", "2.0.0"},
		{"node v20.11.1\n", ""},
		{"gh version 2.107.0 (web test stub)\n", ""},
	} {
		if got := parseVersion("claude", tc.raw); got != tc.want {
			t.Errorf("parseVersion(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestParseVersionRealCLIOutputsAndFallbackRules(t *testing.T) {
	cases := []struct {
		name string
		tool string
		raw  string
		want string
	}{
		{"multica real output", "multica", "multica 0.17.1 (commit: bfdc2dcd8, built: 2026-12-21T09:54:58Z)\ngo: go1.27.5, os/arch: linux/amd64\n", "0.17.1"},
		{"multica go line alone is ignored", "multica", "go: go1.27.5, os/arch: linux/amd64\n", ""},
		{"claude real output", "claude", "2.1.355 (Claude Code)\n", "2.1.355"},
		{"codex real output via alias", "codex", "codex-cli 0.179.0\n", "0.179.0"},
		{"dsh real output bare", "dsh", "0.3.0-rc.4\n", "0.3.0-rc.4"},
		{"codex canonical name", "codex", "codex 0.179.0\n", "0.179.0"},
		{"codex alias is not global", "claude", "codex-cli 0.179.0\n", ""},
		{"other component version only", "claude", "node v20.11.1\n", ""},
		{"bare with parentheses and later tool line", "claude", "2.1.355 (Claude Code)\nclaude 9.9.9\n", "9.9.9"},
		{"diagnostic bare version skipped", "claude", "warning 9.9.9\n2.1.355 (Claude Code)\n", "2.1.355"},
		{"bare suffix must be parenthetical", "claude", "2.1.355 extra\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseVersion(tc.tool, tc.raw); got != tc.want {
				t.Fatalf("parseVersion(%q, %q) = %q, want %q", tc.tool, tc.raw, got, tc.want)
			}
		})
	}
}

func TestSuccessfulCLIProbeDoesNotExposeDiagnostics(t *testing.T) {
	const marker = "SYNTHETIC_SECRET_MARKER_7f3a"
	env := newTestEnv(t)
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if filepath.Base(name) == "dsh" {
			return []byte(marker + "\n"), nil
		}
		return []byte(marker + "\nclaude 1.2.3\n"), nil
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)

	page := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("page status = %d", page.Code)
	}
	if strings.Contains(page.Body.String(), marker) {
		t.Fatal("overview page exposed CLI diagnostic output")
	}
	for _, name := range []string{"claude", "dsh"} {
		api := performRequest(srv, http.MethodGet, "/api/overview/cli/"+name, nil, nil, session)
		if api.Code != http.StatusOK {
			t.Fatalf("%s probe status = %d", name, api.Code)
		}
		if strings.Contains(api.Body.String(), marker) {
			t.Fatalf("%s probe API exposed CLI diagnostic output: %s", name, api.Body.String())
		}
		var info CLIInfo
		if err := json.Unmarshal(api.Body.Bytes(), &info); err != nil {
			t.Fatal(err)
		}
		want := "未知"
		if name == "claude" {
			want = "1.2.3"
		}
		if !info.Available || info.Version != want {
			t.Fatalf("%s probe = %+v, want version %q", name, info, want)
		}
	}
	full := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session)
	if full.Code != http.StatusOK || strings.Contains(full.Body.String(), marker) {
		t.Fatalf("full overview API exposed CLI diagnostic output: code=%d body=%s", full.Code, full.Body.String())
	}
}

func TestDefaultCLIProbeUsesMinimalEnvironment(t *testing.T) {
	env := newTestEnv(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	content := "#!/bin/sh\nif [ -n \"$MULTICA_PROBE_SECRET_MARKER\" ]; then\n  echo \"$MULTICA_PROBE_SECRET_MARKER\"\n  exit 0\nfi\necho 'claude 1.2.3'\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MULTICA_PROBE_SECRET_MARKER", "SYNTHETIC_SECRET_MARKER_7f3a")
	cfg := env.cfg
	cfg.RunCommand = nil
	cfg.LookPath = func(string) (string, error) { return script, nil }
	info := probeCLI(cfg, "claude")
	if !info.Available || info.Status != "可用" || info.Version != "1.2.3" {
		t.Fatalf("probe with default command = %+v", info)
	}
}

func TestDefaultCLIProbeReadsStdoutOnly(t *testing.T) {
	env := newTestEnv(t)
	dir := t.TempDir()
	script := filepath.Join(dir, "claude")
	content := "#!/bin/sh\necho 'claude 9.9.9' >&2\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg
	cfg.RunCommand = nil
	cfg.LookPath = func(string) (string, error) { return script, nil }
	info := probeCLI(cfg, "claude")
	if !info.Available || info.Status != "可用" || info.Version != "未知" {
		t.Fatalf("probe with stderr-only version-like output = %+v", info)
	}
	content = "#!/bin/sh\necho 'warning: claude 9.9.9' >&2\necho 'claude 1.2.3'\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	info = probeCLI(cfg, "claude")
	if !info.Available || info.Status != "可用" || info.Version != "1.2.3" {
		t.Fatalf("probe with stderr diagnostic and stdout version = %+v", info)
	}
}

func TestFormatUptimeAndOSRelease(t *testing.T) {
	uptimeCases := []struct {
		d    time.Duration
		want string
	}{
		{-time.Second, "0 秒"},
		{42 * time.Second, "42 秒"},
		{3*time.Minute + 5*time.Second, "3 分 5 秒"},
		{2*time.Hour + 7*time.Minute, "2 小时 7 分"},
		{3*24*time.Hour + 4*time.Hour, "3 天 4 小时"},
	}
	for _, tc := range uptimeCases {
		if got := formatUptime(tc.d); got != tc.want {
			t.Errorf("formatUptime(%v) = %q, want %q", tc.d, got, tc.want)
		}
	}
	if got := parseOSRelease([]byte("NAME=\"Ubuntu\"\nPRETTY_NAME=\"Ubuntu 24.04.1 LTS\"\n")); got != "Ubuntu 24.04.1 LTS" {
		t.Errorf("parseOSRelease = %q", got)
	}
	if got := parseOSRelease([]byte("NAME=Ubuntu\n")); got != "" {
		t.Errorf("parseOSRelease without pretty name = %q", got)
	}
}

func TestOverviewHTMLAndAPIUseLiveDataWithoutSecrets(t *testing.T) {
	env := newTestEnv(t)
	var mu sync.Mutex
	host := "runtime-test-host"
	env.cfg.Hostname = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		return host, nil
	}
	env.cfg.DefaultWorkspace = "ws-default"
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	target := mustTarget(t, "https://magpie.example")
	if err := srv.store.PutCredential(ServiceMagpie, "magpie_key", target, 1, []byte("synthetic-magpie-secret-value")); err != nil {
		t.Fatalf("PutCredential: %v", err)
	}
	session, _ := loginSession(t, srv)
	api := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session)
	if api.Code != 200 || !strings.Contains(api.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("API status=%d type=%q", api.Code, api.Header().Get("Content-Type"))
	}
	var first Overview
	if err := json.Unmarshal(api.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode API: %v", err)
	}
	if first.Hostname != "runtime-test-host" || len(first.Mounts) != 5 || len(first.CLIs) != 4 {
		t.Fatalf("API overview = %+v", first)
	}

	html := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if html.Code != 200 {
		t.Fatalf("overview HTML status = %d", html.Code)
	}
	body := html.Body.String()
	for _, want := range []string{
		"运行概览", "runtime-test-host", "ubuntu", "dev-test", "main", "ws-default", "/workspace",
		"可写", "multica", "claude", "codex", "dsh", "data-cli-list", "检测中", "暂无记录", "未启动", "刷新",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview HTML missing %q", want)
		}
	}
	for _, forbidden := range []string{"synthetic-magpie-secret-value", testAdminPassword} {
		if strings.Contains(body, forbidden) || strings.Contains(api.Body.String(), forbidden) {
			t.Fatalf("overview leaked secret %q", forbidden)
		}
	}
	master := strings.TrimSpace(string(mustRead(t, env.cfg.MasterKeyFile)))
	if strings.Contains(body, master) || strings.Contains(api.Body.String(), master) {
		t.Fatal("overview leaked master key")
	}

	// Refresh reflects newly collected data and a new timestamp.
	beforeGenerated := first.GeneratedAt
	env.clock.Advance(2 * time.Minute)
	mu.Lock()
	host = "renamed-host"
	mu.Unlock()
	refreshed := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session)
	var second Overview
	if err := json.Unmarshal(refreshed.Body.Bytes(), &second); err != nil {
		t.Fatal(err)
	}
	if second.Hostname != "renamed-host" || second.GeneratedAt == beforeGenerated {
		t.Fatalf("refresh did not update data: first=%+v second=%+v", first, second)
	}
	if html2 := performRequest(srv, http.MethodGet, "/", nil, nil, session); !strings.Contains(html2.Body.String(), "renamed-host") {
		t.Fatal("refreshed overview page did not show renamed host")
	}
}

func TestOverviewHTMLTemplateEscapesHostFields(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Hostname = func() (string, error) { return "<script>alert(1)</script>", nil }
	env.cfg.DeviceName = "\"><img src=x onerror=alert(2)>"
	env.cfg.Getwd = func() (string, error) { return "/workspace/<unsafe>", nil }
	env.cfg.AccessCheck = func(path string) error { return nil }
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	body := rec.Body.String()
	for _, raw := range []string{"<script>alert(1)</script>", "<img src=x onerror=alert(2)>", "/workspace/<unsafe>"} {
		if strings.Contains(body, raw) {
			t.Fatalf("overview HTML did not escape %q", raw)
		}
	}
	for _, escaped := range []string{"&lt;script&gt;alert(1)&lt;/script&gt;", "&lt;unsafe&gt;"} {
		if !strings.Contains(body, escaped) {
			t.Errorf("escaped representation %q missing", escaped)
		}
	}
}

func TestCollectOverviewUsesHomeOSReleaseWhenAvailable(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.ReadFile = func(path string) ([]byte, error) {
		if path == "/etc/os-release" {
			return []byte("PRETTY_NAME=\"Ubuntu 24.04 LTS\"\n"), nil
		}
		return nil, os.ErrNotExist
	}
	got := CollectOverview(env.cfg)
	if got.OS != "Ubuntu 24.04 LTS" || got.Arch == "" {
		t.Fatalf("OS/Arch = %q/%q", got.OS, got.Arch)
	}
}

func TestClassifyStateOverviewSanitizesFailureReasons(t *testing.T) {
	ready := classifyStateOverview(nil)
	if ready.Status != "ready" || ready.Label != "状态正常" || ready.Priority != "" || ready.PrimaryAction != "" {
		t.Fatalf("ready classification = %+v", ready)
	}
	cases := []struct {
		name       string
		err        error
		wantReason string
		wantMsg    string
		wantRecov  string
	}{
		{
			name:       "missing master key",
			err:        fmt.Errorf("%w: /run/secrets/web_master synthetic-internal-detail", ErrStateKey),
			wantReason: "master_key_missing",
			wantMsg:    "主密钥缺失",
			wantRecov:  "备份恢复状态主密钥",
		},
		{
			name:       "unsupported version",
			err:        fmt.Errorf("%w: %w: unsupported version 2", ErrStateCorrupt, ErrStateVersion),
			wantReason: "unsupported_version",
			wantMsg:    "版本高于当前程序支持",
			wantRecov:  "支持该版本的程序",
		},
		{
			name:       "master key mismatch",
			err:        fmt.Errorf("%w: decrypt synthetic-internal-detail", ErrStateDecrypt),
			wantReason: "master_key_mismatch",
			wantMsg:    "与快照不匹配",
			wantRecov:  "与快照匹配的主密钥",
		},
		{
			name:       "corrupt snapshot",
			err:        fmt.Errorf("%w: synthetic-internal-detail", ErrStateCorrupt),
			wantReason: "snapshot_corrupt",
			wantMsg:    "损坏或格式无效",
			wantRecov:  "备份的状态快照",
		},
		{
			name:       "unavailable store",
			err:        errors.New("synthetic-internal-detail: permission denied /data/state.json"),
			wantReason: "unavailable",
			wantMsg:    "不可用",
			wantRecov:  "状态目录挂载与权限",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyStateOverview(tc.err)
			if got.Status != "read_only" || got.Label != "状态只读待恢复" ||
				got.Priority != "需人工恢复" || got.PrimaryAction != "查看恢复步骤" {
				t.Fatalf("classification = %+v", got)
			}
			if got.Reason != tc.wantReason {
				t.Fatalf("reason = %q, want %q", got.Reason, tc.wantReason)
			}
			if !strings.Contains(got.Message, tc.wantMsg) || !strings.Contains(got.Recovery, tc.wantRecov) {
				t.Fatalf("message/recovery = %q / %q", got.Message, got.Recovery)
			}
			combined := got.Label + got.Priority + got.Message + got.Recovery + got.PrimaryAction
			for _, forbidden := range []string{"synthetic-internal-detail", "/run/secrets", "/data/", "permission denied"} {
				if strings.Contains(combined, forbidden) {
					t.Fatalf("classification leaked raw error detail %q: %+v", forbidden, got)
				}
			}
		})
	}
}

func TestCollectOverviewWithStateKeepsUptimeAndRuntimeInReadOnlyMode(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.StartedAt = env.clock.Now()
	env.clock.Advance(95 * time.Minute)
	overview := CollectOverviewWithState(env.cfg, fmt.Errorf("%w: master key", ErrStateKey))
	if overview.State.Status != "read_only" || overview.State.Label != "状态只读待恢复" {
		t.Fatalf("state overview = %+v", overview.State)
	}
	if overview.Uptime != "1 小时 35 分" {
		t.Fatalf("uptime = %q, want current instance uptime even when state is read-only", overview.Uptime)
	}
	if overview.Hostname != "runtime-test-host" || overview.Device != "dev-test" || len(overview.Mounts) != 5 || len(overview.CLIs) != 4 {
		t.Fatalf("runtime details missing in read-only mode: %+v", overview)
	}
	ready := CollectOverviewWithState(env.cfg, nil)
	if ready.State.Status != "ready" || ready.State.Label != "状态正常" || ready.Uptime != "1 小时 35 分" {
		t.Fatalf("ready overview = %+v", ready.State)
	}
}

func TestOverviewHTMLShowsManualRecoveryPriorityAndEmptyStates(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.StartedAt = env.clock.Now()
	env.cfg.DefaultWorkspace = ""
	if err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Start(); err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(90 * time.Minute)
	if err := os.Remove(env.cfg.MasterKeyFile); err != nil {
		t.Fatal(err)
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New with read-only state: %v", err)
	}
	session, _ := loginSession(t, srv)
	api := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("API status = %d", api.Code)
	}
	var overview Overview
	if err := json.Unmarshal(api.Body.Bytes(), &overview); err != nil {
		t.Fatal(err)
	}
	if overview.State.Status != "read_only" || overview.State.Label != "状态只读待恢复" ||
		overview.State.Priority != "需人工恢复" || overview.State.PrimaryAction != "查看恢复步骤" ||
		overview.State.Reason != "master_key_missing" || overview.DefaultWorkspace != "" || overview.Uptime != "1 小时 30 分" {
		t.Fatalf("read-only API overview = %+v", overview)
	}
	html := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if html.Code != http.StatusOK {
		t.Fatalf("HTML status = %d", html.Code)
	}
	body := html.Body.String()
	for _, want := range []string{
		`data-state-status="read_only"`,
		"需人工恢复 · 状态只读待恢复",
		"查看恢复步骤",
		"主密钥缺失",
		"从备份恢复状态主密钥",
		"1 小时 30 分",
		"暂无记录",
		"默认工作区未设置",
		"尚未同步",
		"未选择工具",
		"未启动",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("read-only overview HTML missing %q", want)
		}
	}
	for _, forbidden := range []string{"状态正常", "未配置", "未初始化", "继承", "synthetic-internal-detail", env.cfg.MasterKeyFile} {
		if strings.Contains(body, forbidden) || strings.Contains(api.Body.String(), forbidden) {
			t.Errorf("read-only overview HTML/API contains forbidden %q", forbidden)
		}
	}
}

func TestOverviewPageShellDoesNotWaitForCLIProbes(t *testing.T) {
	env := newTestEnv(t)
	release := make(chan struct{})
	var calls int32
	env.cfg.CLIProbeTimeout = 5 * time.Second
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		atomic.AddInt32(&calls, 1)
		if filepath.Base(name) == "dsh" {
			select {
			case <-release:
				return []byte("dsh 9.9.9\n"), nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return []byte(filepath.Base(name) + " 1.0.0-test\n"), nil
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)

	start := time.Now()
	page := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("overview page shell waited for CLI probes: %v", elapsed)
	}
	if page.Code != http.StatusOK {
		t.Fatalf("overview page status = %d", page.Code)
	}
	body := page.Body.String()
	for _, want := range []string{
		"运行概览", "runtime-test-host", "可写", "data-cli-list",
		`data-cli-name="claude"`, `data-cli-name="codex"`, `data-cli-name="dsh"`, `id="overview-harness-link"`, `href="/harness"`,
		`data-cli-state="loading"`, "检测中", "cli-retry", "/static/app.js",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("overview shell missing %q", want)
		}
	}
	if strings.Contains(body, "1.0.0-test") || strings.Contains(body, "9.9.9") {
		t.Fatal("overview shell included probe output instead of loading the shell first")
	}
	if got := atomic.LoadInt32(&calls); got != 0 {
		t.Fatalf("GET / invoked %d CLI probes synchronously", got)
	}

	// A completed CLI is available while another probe is still blocked.
	multica := performRequest(srv, http.MethodGet, "/api/overview/cli/multica", nil, nil, session)
	if multica.Code != http.StatusOK {
		t.Fatalf("multica probe status = %d body=%s", multica.Code, multica.Body.String())
	}
	var info CLIInfo
	if err := json.Unmarshal(multica.Body.Bytes(), &info); err != nil {
		t.Fatal(err)
	}
	if info.Name != "multica" || !info.Available || info.Version != "1.0.0-test" {
		t.Fatalf("multica probe = %+v", info)
	}

	slowDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		slowDone <- performRequest(srv, http.MethodGet, "/api/overview/cli/dsh", nil, nil, session)
	}()
	select {
	case got := <-slowDone:
		t.Fatalf("blocked probe returned before release: %d", got.Code)
	case <-time.After(80 * time.Millisecond):
	}
	// While dsh is blocked its own request is independent; a retry after
	// release succeeds.
	close(release)
	select {
	case got := <-slowDone:
		if got.Code != http.StatusOK {
			t.Fatalf("dsh probe status = %d", got.Code)
		}
		var dsh CLIInfo
		if err := json.Unmarshal(got.Body.Bytes(), &dsh); err != nil {
			t.Fatal(err)
		}
		if !dsh.Available || dsh.Version != "9.9.9" {
			t.Fatalf("dsh probe = %+v", dsh)
		}
	case <-time.After(time.Second):
		t.Fatal("dsh probe did not finish after release")
	}

	unauth := performRequest(srv, http.MethodGet, "/api/overview/cli/multica", nil, nil)
	if unauth.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized CLI probe status = %d", unauth.Code)
	}
	unknown := performRequest(srv, http.MethodGet, "/api/overview/cli/unknown", nil, nil, session)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("unknown CLI probe status = %d", unknown.Code)
	}
	js := performRequest(srv, http.MethodGet, "/static/app.js", nil, nil)
	for _, want := range []string{
		`data-cli-list`, `.cli-row`, `/api/overview/cli/`, `.cli-retry`,
		`response.status === 401`, `window.location.assign("/")`,
	} {
		if !strings.Contains(js.Body.String(), want) {
			t.Errorf("overview script missing independent probe/retry behavior %q", want)
		}
	}
}

func TestOverviewCLIProbeRetryAfterFailure(t *testing.T) {
	env := newTestEnv(t)
	var attempts int32
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if filepath.Base(name) == "codex" && atomic.AddInt32(&attempts, 1) == 1 {
			return []byte("diagnostic failure"), errors.New("exit status 1")
		}
		return []byte(filepath.Base(name) + " 1.0.0-test\n"), nil
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	first := performRequest(srv, http.MethodGet, "/api/overview/cli/codex", nil, nil, session)
	var failed CLIInfo
	if err := json.Unmarshal(first.Body.Bytes(), &failed); err != nil {
		t.Fatal(err)
	}
	if failed.Available || failed.Status != "检测失败" || failed.Version != "未知" {
		t.Fatalf("first probe = %+v", failed)
	}
	second := performRequest(srv, http.MethodGet, "/api/overview/cli/codex", nil, nil, session)
	var retried CLIInfo
	if err := json.Unmarshal(second.Body.Bytes(), &retried); err != nil {
		t.Fatal(err)
	}
	if !retried.Available || retried.Status != "可用" || retried.Version != "1.0.0-test" {
		t.Fatalf("retried probe = %+v", retried)
	}
}

func TestExpiredSessionLogoutReturnsToVerificationAndReauthEntersOverview(t *testing.T) {
	srv, env := newTestServer(t)
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	env.clock.Advance(DefaultSessionIdle + time.Second)

	// The expired browser logout goes back to the verification page rather
	// than ending on a plain-text 401.
	logout := performRequest(srv, http.MethodPost, "/logout", url.Values{"csrf_token": {csrf}},
		map[string]string{"Origin": "https://127.0.0.1:18443"}, session)
	if logout.Code != http.StatusSeeOther || logout.Header().Get("Location") != "/" {
		t.Fatalf("expired logout status=%d location=%q body=%.200s", logout.Code, logout.Header().Get("Location"), logout.Body.String())
	}
	if cleared := cookieByName(logout, sessionCookieName); cleared == nil || cleared.MaxAge >= 0 {
		t.Fatalf("expired logout did not clear session cookie: %+v", cleared)
	}
	// Expired API requests keep returning 401 JSON.
	api := performRequest(srv, http.MethodGet, "/api/overview", nil, nil, session)
	if api.Code != http.StatusUnauthorized || !strings.Contains(api.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("expired API status=%d type=%q", api.Code, api.Header().Get("Content-Type"))
	}
	cliAPI := performRequest(srv, http.MethodGet, "/api/overview/cli/multica", nil, nil, session)
	if cliAPI.Code != http.StatusUnauthorized {
		t.Fatalf("expired CLI API status=%d", cliAPI.Code)
	}
	loginPage := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if loginPage.Code != http.StatusOK || !strings.Contains(loginPage.Body.String(), "进入管理台") ||
		strings.Contains(loginPage.Body.String(), "data-cli-list") {
		t.Fatalf("expired page did not return only the verification page: status=%d body=%.300s", loginPage.Code, loginPage.Body.String())
	}
	// Re-verification lands only on the overview shell.
	pre, loginCSRF := getLoginPreSession(t, srv)
	relogin := performRequest(srv, http.MethodPost, "/login", url.Values{
		"csrf_token": {loginCSRF}, "password": {testAdminPassword},
	}, map[string]string{"Origin": "https://127.0.0.1:18443"}, pre)
	if relogin.Code != http.StatusSeeOther || relogin.Header().Get("Location") != "/" {
		t.Fatalf("relogin status=%d location=%q", relogin.Code, relogin.Header().Get("Location"))
	}
	newSession := cookieByName(relogin, sessionCookieName)
	if newSession == nil {
		t.Fatal("relogin did not issue session")
	}
	overview := performRequest(srv, http.MethodGet, "/", nil, nil, newSession)
	if overview.Code != http.StatusOK || !strings.Contains(overview.Body.String(), "data-cli-list") ||
		strings.Contains(overview.Body.String(), "进入管理台") {
		t.Fatalf("post-verification page was not the overview: status=%d", overview.Code)
	}
}

func TestOverviewDaemonCardReflectsActualState(t *testing.T) {
	srv, _ := newTestServer(t)
	states := []struct {
		name       string
		multica    *OverviewMultica
		wantStrong string
		wantLink   bool
	}{
		{name: "resource missing", multica: nil, wantStrong: `<strong>未启动</strong>`},
		{name: "not started", multica: &OverviewMultica{State: MulticaStateNeedLogin, DaemonRunning: false}, wantStrong: `<strong>未启动</strong>`},
		{name: "running", multica: &OverviewMultica{State: MulticaStateRunning, DaemonRunning: true}, wantStrong: `<strong>运行中</strong>`},
		{name: "stopped", multica: &OverviewMultica{State: MulticaStateStopped, DaemonRunning: false}, wantStrong: `<strong>已停止</strong>`, wantLink: true},
		{name: "daemon error state", multica: &OverviewMultica{State: MulticaStateDaemonError, DaemonRunning: false}, wantStrong: `<strong>daemon 异常</strong>`},
		{name: "daemon failure", multica: &OverviewMultica{State: MulticaStateNeedLogin, DaemonRunning: false, DaemonFailure: &FailureInfo{Class: FailureUnknown, Reason: "startup failed"}}, wantStrong: `<strong>daemon 异常</strong>`},
	}
	for _, tc := range states {
		t.Run(tc.name, func(t *testing.T) {
			var buffer bytes.Buffer
			data := overviewPageData{
				Overview: Overview{
					Hostname: "host", OS: "Ubuntu", Arch: "amd64", User: "ubuntu",
					Device: "dev", Profile: "main", UpdatedLabel: "09:00 UTC",
					Multica: tc.multica,
				},
				CSRF: "csrf",
			}
			if err := srv.overviewTmpl.Execute(&buffer, data); err != nil {
				t.Fatal(err)
			}
			html := buffer.String()
			if !strings.Contains(html, tc.wantStrong) {
				t.Fatalf("overview card missing %q:\n%s", tc.wantStrong, html)
			}
			if tc.wantLink {
				if !strings.Contains(html, `<a class="button-link" href="/multica">启动 daemon</a>`) {
					t.Fatalf("stopped card missing start daemon link")
				}
			} else if strings.Contains(html, `href="/multica">启动 daemon</a>`) {
				t.Fatalf("non-stopped card showed start daemon link")
			}
		})
	}
}
