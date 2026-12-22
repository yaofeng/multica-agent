package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
	wantDisplays := []string{"/workspace", "~/.multica", "~/.dsh", "~/.codex", "~/.claude"}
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
		if cli.Name != want || !cli.Available || cli.Status != "可用" || cli.Path != "/usr/local/bin/"+want || cli.Version != want+" 1.0.0-test" {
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
		{"可写", true, true},
		{"不可写", true, false},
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
	if overview.CLIs[0].Name != "multica" || !overview.CLIs[0].Available || overview.CLIs[0].Version != "multica 2.3.4" {
		t.Errorf("multica = %+v", overview.CLIs[0])
	}
	if overview.CLIs[1].Name != "claude" || overview.CLIs[1].Available || overview.CLIs[1].Status != "未找到" || overview.CLIs[1].Path != "" {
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
		{"normal", nil, "codex 0.9.0\n", nil, false, false, "可用", true, "codex 0.9.0"},
		{"first line only and controls stripped", nil, "claude \x1b[31m1.2.3\x1b[0m\nsecond line", nil, false, false, "可用", true, "claude [31m1.2.3[0m"},
		{"empty output", nil, "  \n", nil, false, false, "可用", true, "未知"},
		{"lookup failure", errors.New("missing"), "", nil, false, false, "未找到", false, "未知"},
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
		"可写", "multica", "claude", "codex", "dsh", "1.0.0-test", "暂无记录", "未启动", "刷新",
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
