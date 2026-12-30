package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeHarnessScript(t *testing.T, path, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho " + version + "\n" +
		"if [ \"$1\" = \"--profile\" ] && [ \"$2\" = \"multica\" ] && [ \"$3\" = \"--probe\" ]; then\n" +
		"  echo '{\"v\":1,\"type\":\"probe\",\"runtime\":\"dsh\",\"plugin_version\":\"0.2.1-private.1\",\"protocol_version\":1}'\n" +
		"  exit 0\n" +
		"fi\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func harnessTestRunCommand(ctx context.Context, name string, args ...string) ([]byte, error) {
	raw, err := os.ReadFile(name)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "echo ") {
			return []byte(strings.TrimSpace(strings.TrimPrefix(line, "echo ")) + "\n"), nil
		}
	}
	return nil, errors.New("no version in test script")
}

func writeHarnessFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, path, data)
}

func setupHarnessTestEnv(t *testing.T, versions map[string]string) (*testEnv, string) {
	t.Helper()
	env := newTestEnv(t)
	root := filepath.Join(env.dir, "harness")
	image := filepath.Join(env.dir, "image")
	env.cfg.HarnessDir = root
	env.cfg.HarnessImageDir = image
	env.cfg.HarnessStartupFile = filepath.Join(env.dir, "data", "harness-startup.json")
	env.cfg.ContainerInitFile = filepath.Join(env.dir, "container-init", "container-init.json")
	env.cfg.RunCommand = harnessTestRunCommand
	for tool, version := range versions {
		writeHarnessScript(t, filepath.Join(image, "bin", tool), version)
		if err := os.WriteFile(filepath.Join(image, tool+".version"), []byte(version+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	env.cfg.DSHWrapperPath = filepath.Join(env.dir, "bin", "multica-dsh-wrapper")
	env.cfg.CodexWrapperPath = filepath.Join(env.dir, "bin", "multica-codex-wrapper")
	for _, wrapper := range []string{env.cfg.DSHWrapperPath, env.cfg.CodexWrapperPath} {
		if err := os.MkdirAll(filepath.Dir(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return env, root
}

func TestHarnessInitializationLinksAndPageView(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	// Tool config files with Magpie content.
	dshPath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	writeHarnessFile(t, dshPath, []byte("- id: llm-pi-ai\n  name: \"@deepseek-ai/dsh-llm-pi-ai\"\n  config:\n    providers:\n      magpie:\n        baseURL: https://magpie.test/v1\n        apiKeyEnv: MAGPIE_API_KEY\n        models:\n          - id: m1\n          - id: m2\n- id: agent-default-model\n  name: \"@deepseek-ai/dsh-agent-default-model\"\n  config:\n    provider: magpie\n    model: m1\n- id: mcp-magpie-web-search\n  name: \"@deepseek-ai/dsh-mcp-client\"\n  config:\n    serverName: magpie-web-search\n- id: mcp-custom\n  name: custom\n"))
	// The global DSH patch file holds the managed MCP entries and overlaps
	// one server with the profile; the card must merge both files and dedupe.
	writeHarnessFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml"), []byte("- id: mcp-magpie-web-search\n  name: \"@deepseek-ai/dsh-mcp-client\"\n  config:\n    serverName: magpie-web-search\n- id: mcp-magpie-hub\n  name: \"@deepseek-ai/dsh-mcp-client\"\n  config:\n    serverName: magpie-hub\n- id: mcp-magpie-vision\n  name: \"@deepseek-ai/dsh-mcp-client\"\n  config:\n    serverName: magpie-vision\n"))
	codexDir := filepath.Join(home, ".codex")
	writeHarnessFile(t, filepath.Join(codexDir, "config.toml"), []byte("model = \"m1\"\n[model_providers.magpie]\nbase_url = \"https://magpie.test/v1\"\nenv_key = \"MAGPIE_API_KEY\"\n[mcp_servers.magpie-hub]\ncommand = \"x\"\n[mcp_servers.other]\ncommand = \"y\"\n"))
	writeHarnessFile(t, filepath.Join(codexDir, "models.json"), []byte(`{"models":[{"slug":"m1"},{"slug":"m2"}]}`))
	claudeDir := filepath.Join(home, ".claude")
	writeHarnessFile(t, filepath.Join(claudeDir, "settings.json"), []byte(`{"env":{"ANTHROPIC_BASE_URL":"https://magpie.test","ANTHROPIC_AUTH_TOKEN":"sk-secret"},"modelPicker":{"options":[{"id":"m1"}]}}`))
	writeHarnessFile(t, filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"magpie-vision":{},"other":{}}}`))

	selection, err := ensureHarnessInitialized(env.cfg.withDefaults())
	if err != nil {
		t.Fatalf("ensureHarnessInitialized: %v", err)
	}
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if selection.Current[tool] != "1.0.0" || selection.Initial[tool] != "1.0.0" {
			t.Fatalf("selection[%s] = %+v", tool, selection)
		}
		link := filepath.Join(root, "bin", tool)
		if target, err := os.Readlink(link); err != nil || !strings.Contains(target, "versions/"+tool+"/1.0.0/bin/"+tool) {
			t.Fatalf("bin link %s = %q err=%v", link, target, err)
		}
	}
	// Idempotent and persists a user selection.
	if _, err := ensureHarnessInitialized(env.cfg.withDefaults()); err != nil {
		t.Fatal(err)
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	rec := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /harness = %d body=%s stderr=%s", rec.Code, rec.Body.String(), env.stderr.String())
	}
	page := rec.Body.String()
	for _, want := range []string{
		`id="harness-page"`, "同步配置", "全部刷新", "DSH", "Codex", "Claude Code",
		"镜像预装", "受管配置", "默认模型", "任务密钥可用", "文件凭据已写入", "配置文件",
		"管理版本", "详情", "启动记录", "配置摘要", "升级影响", `href="/harness/sync"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("harness page missing %q", want)
		}
	}
	rawHarness, err := os.ReadFile(filepath.Join("templates", "harness.html"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"其他版本", "更多已发布版本", "升级影响", "配置摘要", `data-harness-detail-panel`} {
		if !strings.Contains(string(rawHarness), want) {
			t.Errorf("harness template missing %q", want)
		}
	}
	if strings.Contains(page, "宿主机共享") || strings.Contains(page, "同步此工具") {
		t.Error("harness page keeps removed host-shared or per-tool sync copy")
	}
	view := srv.harnessPageView("session")
	for _, tool := range view.Tools {
		switch tool.ID {
		case "dsh":
			if tool.Summary.ManagedModels != 2 || tool.Summary.MCPCount != 3 || tool.Summary.DefaultModel != "m1" || tool.Summary.Gateway != "https://magpie.test/v1" || tool.Summary.KeyStatus != "任务密钥可用" {
				t.Errorf("dsh summary = %+v", tool.Summary)
			}
		case "codex":
			if tool.Summary.ManagedModels != 2 || tool.Summary.MCPCount != 1 || tool.Summary.DefaultModel != "m1" || tool.Summary.KeyStatus != "任务密钥可用" {
				t.Errorf("codex summary = %+v", tool.Summary)
			}
		case "claude":
			if tool.Summary.ManagedModels != 1 || tool.Summary.MCPCount != 1 || tool.Summary.Gateway != "https://magpie.test" || tool.Summary.KeyStatus != "文件凭据已写入" {
				t.Errorf("claude summary = %+v", tool.Summary)
			}
		}
		if !tool.Executable {
			t.Errorf("%s not executable", tool.ID)
		}
	}

	// Upgrade selection changes install source to user-installed.
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "2.0.0", "bin", "dsh"), "2.0.0")
	selection.Current["dsh"] = "2.0.0"
	selection.Previous["dsh"] = "1.0.0"
	if err := writeHarnessSelection(env.cfg.withDefaults(), selection); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureHarnessInitialized(env.cfg.withDefaults()); err != nil {
		t.Fatal(err)
	}
	view = srv.harnessPageView("session")
	if view.Tools[0].InstallSource != "用户安装" || view.Tools[0].CurrentVersion != "2.0.0" || view.Tools[0].PreviousVersion != "1.0.0" {
		t.Fatalf("upgraded dsh view = %+v", view.Tools[0])
	}
}

func TestSyncTemplateFormFlowRendersWithoutError(t *testing.T) {
	tmpl, err := parsePageTemplate("sync")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	data := syncPageData{
		View: SyncPageView{
			Entry:  SyncEntryView{Kind: "form"},
			Source: SyncSourceView{Mode: ConnectionModeInherited, KeyConfigured: true},
			Models: []SyncModelOption{{ID: "m1", Name: "Model 1"}},
		},
		CSRF: "csrf-test",
		Now:  time.Date(2026, 12, 23, 8, 30, 0, 0, time.UTC),
	}
	if err := tmpl.Execute(&buf, data); err != nil {
		t.Fatalf("sync template form render: %v", err)
	}
	page := buf.String()
	for _, want := range []string{
		`id="harness-sync-root"`, `id="harness-sync-step-preview"`, `id="harness-sync-step-confirm"`,
		`id="harness-sync-step-result"`, `id="harness-sync-scope-drawer"`, `id="harness-sync-confirm-submit"`,
		`id="harness-sync-uncompared"`, `id="harness-sync-uncompared-retry"`, "未完成最新信息比对", "重试获取最新信息",
		`id="harness-sync-claude-warning"`, `id="harness-sync-claude-warning-files"`, "本地 → 同步后", "查看未变化的文件",
		`id="harness-sync-rebuild-note-text"`, "确认写入", "重新预览",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("rendered form sync page missing %q", want)
		}
	}
	if strings.Contains(page, "宿主机共享") {
		t.Error("rendered form sync page keeps removed host-shared hint")
	}
}

func TestHarnessRedirectAndNewSyncFlowMarkup(t *testing.T) {
	srv, _ := newTestServer(t)
	session, _ := loginSession(t, srv)
	for _, query := range []string{"", "?result=1", "?result=1&x=2"} {
		rec := performRequest(srv, http.MethodGet, "/sync"+query, nil, nil, session)
		if rec.Code != http.StatusFound {
			t.Fatalf("GET /sync%s = %d", query, rec.Code)
		}
		if loc := rec.Header().Get("Location"); loc != "/harness/sync"+query {
			t.Fatalf("redirect %s -> %q", query, loc)
		}
	}
	rec := performRequest(srv, http.MethodGet, "/harness/sync", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /harness/sync = %d", rec.Code)
	}
	page := rec.Body.String()
	for _, want := range []string{`data-harness-flow="true"`, `href="/harness"`, "同步配置"} {
		if !strings.Contains(page, want) {
			t.Errorf("harness sync page missing %q", want)
		}
	}
	raw, err := os.ReadFile(filepath.Join("templates", "sync.html"))
	if err != nil {
		t.Fatal(err)
	}
	tmpl := string(raw)
	for _, want := range []string{
		"差异预览", "确认写入", "同步结果",
		`id="harness-sync-scope-drawer"`, "调整范围", "带回上次范围", "模型和网关配置", "MCP",
		`id="harness-sync-claude-warning"`, `id="harness-sync-claude-warning-files"`,
		`id="harness-sync-rebuild-note-text"`, `id="harness-sync-scope-warning-title"`,
		`id="harness-sync-preview-hint-text"`, `id="harness-sync-error-retry"`, "重新获取并比对",
		"下次重建时将自动恢复 DSH 和 Codex；Claude Code 需手动同步。",
		`id="harness-sync-confirm-submit"`, "确认写入", "刷新", "重新预览", "返回 Harness",
		`id="harness-sync-diff-table"`, "本地 → 同步后", "查看未变化的文件", "仅重新预览失败项",
	} {
		if !strings.Contains(tmpl, want) {
			t.Errorf("sync.html missing harness flow markup %q", want)
		}
	}
	if strings.Contains(tmpl, "宿主机共享") {
		t.Error("new sync page still contains removed host-shared hint")
	}
	for _, stale := range []string{"取消勾选只影响本次同步", "下次重建仍可按本次范围恢复"} {
		if strings.Contains(tmpl, stale) {
			t.Errorf("new sync page still contains stale recovery scope copy %q", stale)
		}
	}
	start := strings.Index(tmpl, `id="harness-sync-root"`)
	end := strings.Index(tmpl, `id="legacy-sync-flow"`)
	newFlow := tmpl
	if start >= 0 && end > start {
		newFlow = tmpl[start:end]
	}
	if strings.Contains(newFlow, "claude_consent") || strings.Contains(newFlow, "我已了解") || strings.Contains(newFlow, "二次确认") {
		t.Error("new sync flow added an extra Claude confirmation checkbox")
	}
	if !strings.Contains(newFlow, "确认写入") {
		t.Error("new flow missing single confirm button")
	}
}

func TestHarnessRegistryVersionsAPIAndRefresh(t *testing.T) {
	meta := func(name string) string {
		payload := map[string]any{
			"name":      name,
			"dist-tags": map[string]string{"latest": "2.0.0"},
			"versions": map[string]any{
				"1.0.0":      map[string]any{"version": "1.0.0", "dist": map[string]any{"tarball": "https://example.invalid/1.tgz", "integrity": "sha512-AAAA"}},
				"1.5.0":      map[string]any{"version": "1.5.0", "dist": map[string]any{"tarball": "https://example.invalid/15.tgz", "integrity": "sha512-AAAA"}},
				"2.0.0":      map[string]any{"version": "2.0.0", "dist": map[string]any{"tarball": "https://example.invalid/2.tgz", "integrity": "sha512-AAAA"}},
				"3.0.0-rc.1": map[string]any{"version": "3.0.0-rc.1", "dist": map[string]any{"tarball": "https://example.invalid/3.tgz", "integrity": "sha512-AAAA"}},
			},
		}
		raw, _ := json.Marshal(payload)
		return string(raw)
	}
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, _ := strings.CutPrefix(r.URL.Path, "/")
		path = strings.ReplaceAll(path, "%2F", "/")
		if !strings.HasPrefix(path, "@") || !strings.Contains(path, "/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(meta(path)))
	}))
	defer registry.Close()
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	env.cfg.HarnessRegistry = registry.URL
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, csrf := newBAPISession(t, srv)
	if _, err := ensureHarnessInitialized(env.cfg.withDefaults()); err != nil {
		t.Fatal(err)
	}

	// Versions API: stable only by default, prereleases opt-in, query filter.
	rec := performRequest(srv, http.MethodGet, "/api/harness/versions?tool=dsh", nil, map[string]string{"Accept": "application/json"}, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("versions status = %d body=%s", rec.Code, rec.Body.String())
	}
	var list HarnessVersionList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.LatestVersion != "2.0.0" || len(list.Versions) != 3 || list.Versions[0].Version != "2.0.0" || !list.Versions[0].Latest {
		t.Fatalf("stable versions = %+v", list)
	}
	rec = performRequest(srv, http.MethodGet, "/api/harness/versions?tool=dsh&include_prerelease=1&q=3.0", nil, map[string]string{"Accept": "application/json"}, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("pre versions status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Versions) != 1 || list.Versions[0].Version != "3.0.0-rc.1" {
		t.Fatalf("prerelease filter = %+v", list)
	}
	// Refresh API requires CSRF and updates cards + cache.
	rec = performRequest(srv, http.MethodPost, "/api/harness/refresh", nil, nil, session)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("refresh without CSRF = %d", rec.Code)
	}
	code, body := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/refresh", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("refresh = %d %+v", code, body)
	}
	if _, err := os.Stat(filepath.Join(root, "registry-cache.json")); err != nil {
		t.Fatalf("registry cache missing: %v", err)
	}
	apiCode, apiBody := apiJSONCall(t, srv, session, "", http.MethodGet, "/api/harness", nil)
	if apiCode != http.StatusOK {
		t.Fatalf("GET /api/harness = %d", apiCode)
	}
	rawTools, _ := json.Marshal(apiBody["tools"])
	var tools []HarnessToolView
	if err := json.Unmarshal(rawTools, &tools); err != nil {
		t.Fatal(err)
	}
	rawToolList, _ := apiBody["tools"].([]any)
	if len(rawToolList) != len(tools) {
		t.Fatalf("tools payload shape = %T", apiBody["tools"])
	}
	for i, tool := range tools {
		if !tool.LatestKnown || tool.LatestVersion != "2.0.0" {
			t.Errorf("%s latest = %+v", tool.ID, tool)
		}
		toolMap, _ := rawToolList[i].(map[string]any)
		if _, ok := toolMap["daemon_runtime"]; !ok {
			t.Errorf("%s /api/harness payload missing daemon_runtime: %v", tool.ID, toolMap)
		}
	}
	if code, _ := apiJSONCall(t, srv, session, "", http.MethodGet, "/api/harness/versions?tool=unknown", nil); code != http.StatusBadRequest {
		t.Fatalf("unknown tool versions status = %d", code)
	}
}

func TestVerifyHarnessTarballIntegrity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "pkg.tgz")
	writeTestFile(t, path, []byte("hello"))
	// sha512("hello")
	integrity := "sha512-m3HSJL1i83hdltRq0+o9czGb+8KJDKra4t/0BRM9OUO5H5GfH/0V7H9v4LbY3Z0dI7k0kM2k6hLZpQ0l1oA=="
	// Use sha256 for deterministic match: sha256("hello") = 2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824
	sha256Integrity := "sha256-LPJNul+wow4m6DsqxbninhsWHlwfp0JecwQzYpOLmCQ="
	if err := verifyHarnessTarball(path, sha256Integrity, ""); err != nil {
		t.Fatalf("valid integrity rejected: %v", err)
	}
	if err := verifyHarnessTarball(path, integrity, ""); err == nil {
		t.Fatal("wrong integrity accepted")
	}
	if err := verifyHarnessTarball(path, "", "aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d"); err != nil {
		// sha1("hello") = aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d
		t.Fatalf("valid shasum rejected: %v", err)
	}
	if err := verifyHarnessTarball(path, "", "0000000000000000000000000000000000000000"); err == nil {
		t.Fatal("wrong shasum accepted")
	}
}

func TestApplyHarnessVersionOfflineRestoreSwitchAndRollback(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", "")
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	// Install a newer user version locally, switch to it, then restore initial offline.
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "2.0.0", "bin", "dsh"), "2.0.0")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "2.0.0")
	if !res.OK || res.Version != "2.0.0" {
		t.Fatalf("switch result = %+v", res)
	}
	for _, want := range []string{"仅新任务生效，已运行任务不受影响", "可重启 daemon"} {
		if !strings.Contains(res.Steps[3].Detail, want) {
			t.Errorf("entry step detail missing %q: %q", want, res.Steps[3].Detail)
		}
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "2.0.0" {
		t.Fatalf("link version after switch = %q", got)
	}
	// Rollback returns to 1.0.0.
	res = applyHarnessVersion(context.Background(), cfg, tool, harnessActionRollback, "")
	if !res.OK || res.Version != "1.0.0" {
		t.Fatalf("rollback result = %+v", res)
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "1.0.0" {
		t.Fatalf("link version after rollback = %q", got)
	}
	// Restore initial offline should work even if the user version dir is gone.
	if err := os.RemoveAll(filepath.Join(root, "versions", "dsh", "1.0.0")); err != nil {
		t.Fatal(err)
	}
	res = applyHarnessVersion(context.Background(), cfg, tool, harnessActionRestoreInitial, "")
	if !res.OK || res.Version != "1.0.0" || res.Source != "initial" {
		t.Fatalf("restore initial result = %+v", res)
	}
	for _, step := range res.Steps {
		if step.Status != harnessStepOK {
			t.Errorf("step %+v not ok", step)
		}
	}
	selection, err := readHarnessSelection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if selection.Current["dsh"] != "1.0.0" {
		t.Fatalf("current after restore = %+v", selection)
	}
	if _, err := os.Stat(harnessToolBin(cfg, "dsh", "1.0.0")); err != nil {
		t.Fatalf("initial bin not re-seeded: %v", err)
	}
}

func TestApplyHarnessVersionRollbackOnEntryFailure(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", "")
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "2.0.0", "bin", "dsh"), "2.0.0")
	// Replace the task wrapper with a directory so entry verification fails after switch.
	if err := os.Remove(cfg.DSHWrapperPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(cfg.DSHWrapperPath, 0o755); err != nil {
		t.Fatal(err)
	}
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "2.0.0")
	if res.OK || res.Steps[3].Status != harnessStepFailed {
		t.Fatalf("expected entry failure, got %+v", res)
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "1.0.0" {
		t.Fatalf("link version after failed switch = %q", got)
	}
	selection, _ := readHarnessSelection(cfg)
	if selection.Current["dsh"] != "1.0.0" {
		t.Fatalf("selection not rolled back: %+v", selection)
	}
}

func TestHarnessVersionApplyAPIAuthCSRFAndLock(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", "")
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ensureHarnessInitialized(env.cfg.withDefaults()); err != nil {
		t.Fatal(err)
	}
	session, csrf := newBAPISession(t, srv)
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "2.0.0", "bin", "dsh"), "2.0.0")
	// Unauthenticated.
	code, _ := apiJSONCall(t, srv, nil, "", http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "dsh", "version": "2.0.0", "action": "switch"})
	if code != http.StatusUnauthorized {
		t.Fatalf("unauth apply = %d", code)
	}
	// Missing CSRF.
	code, _ = apiJSONCall(t, srv, session, "", http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "dsh", "version": "2.0.0", "action": "switch"})
	if code != http.StatusForbidden {
		t.Fatalf("no-csrf apply = %d", code)
	}
	// Invalid tool/action/version format.
	if code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "x", "version": "2.0.0"}); code != http.StatusBadRequest {
		t.Fatalf("invalid tool status = %d", code)
	}
	if code, _ := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "dsh", "version": "2.0.0", "action": "bogus"}); code != http.StatusBadRequest {
		t.Fatalf("invalid action status = %d", code)
	}
	if code, body := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "dsh", "version": "../bad", "action": "switch"}); code != http.StatusBadRequest {
		t.Fatalf("invalid version status = %d body=%+v", code, body)
	}
	// Held write lock returns conflict, keeping version unchanged.
	release, err := srv.runtime.beginWrite()
	if err != nil {
		t.Fatalf("beginWrite: %v", err)
	}
	code, body := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "dsh", "version": "2.0.0", "action": "switch"})
	release()
	if code != http.StatusConflict || body["ok"] == true {
		t.Fatalf("locked apply = %d %+v", code, body)
	}
	// Seed the probe cache, then verify a version switch invalidates it.
	code, _ = apiJSONCall(t, srv, session, "", http.MethodGet, "/api/harness", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/harness before switch = %d", code)
	}
	generationBefore := srv.harnessProbes.generationValue()
	// Normal switch succeeds and is readable through the Harness API.
	code, body = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/harness/version/apply", map[string]any{"tool": "dsh", "version": "2.0.0", "action": "switch"})
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("switch apply = %d %+v", code, body)
	}
	if got := srv.harnessProbes.generationValue(); got <= generationBefore {
		t.Fatalf("version switch did not invalidate probe cache: generation %d -> %d", generationBefore, got)
	}
	_, apiBody := apiJSONCall(t, srv, session, "", http.MethodGet, "/api/harness", nil)
	rawTools, _ := json.Marshal(apiBody["tools"])
	var tools []HarnessToolView
	_ = json.Unmarshal(rawTools, &tools)
	if tools[0].ID != "dsh" || tools[0].CurrentVersion != "2.0.0" || tools[0].InstallSource != "用户安装" {
		t.Fatalf("dsh view after apply = %+v", tools[0])
	}
}

func TestHarnessContainerFirstStartAndStartupRecord(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	rt := srv.runtime
	if !rt.ensureHarnessContainerStart() {
		t.Fatal("fresh container was not detected as first start")
	}
	if rt.harnessStartupTrigger() != "container_first_start" {
		t.Fatalf("first trigger = %q", rt.harnessStartupTrigger())
	}
	// A new controller in the same container layer sees normal restart.
	srv2, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if srv2.runtime.ensureHarnessContainerStart() {
		t.Fatal("normal restart was treated as container first start")
	}
	if got := srv2.runtime.harnessStartupTrigger(); got != "normal_restart" {
		t.Fatalf("restart trigger = %q", got)
	}
	record := srv.runtime.buildHarnessStartupRecord("container_first_start")
	if record.Trigger != "container_first_start" || record.TriggerText != "容器首次启动" {
		t.Fatalf("trigger fields = %+v", record)
	}
	if len(record.Items) != 3 {
		t.Fatalf("startup items = %+v", record.Items)
	}
	var claude *HarnessStartupItem
	for i := range record.Items {
		if record.Items[i].Tool == "claude" {
			claude = &record.Items[i]
		}
	}
	if claude == nil || claude.Status != "skipped" {
		t.Fatalf("claude startup item = %+v", claude)
	}
	srv.runtime.recordHarnessStartup("container_first_start")
	rec := performRequest(srv, http.MethodGet, "/harness", nil, nil, mustLogin(t, srv))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "容器首次启动") || !strings.Contains(rec.Body.String(), "启动记录") {
		t.Fatalf("harness page startup record status=%d", rec.Code)
	}
	apiRec := performRequest(srv, http.MethodGet, "/api/harness/startup", nil, map[string]string{"Accept": "application/json"}, mustLogin(t, srv))
	if apiRec.Code != http.StatusOK || !strings.Contains(apiRec.Body.String(), `"trigger":"container_first_start"`) {
		t.Fatalf("startup API = %d %s", apiRec.Code, apiRec.Body.String())
	}
}

func mustLogin(t *testing.T, srv *Server) *http.Cookie {
	t.Helper()
	session, _ := loginSession(t, srv)
	return session
}

func TestHarnessInstallFromRegistryWithSeams(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", "")
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{
			"name":      "@deepseek-ai/dsh",
			"dist-tags": map[string]string{"latest": "3.0.0"},
			"versions": map[string]any{
				"3.0.0": map[string]any{"version": "3.0.0", "dist": map[string]any{"tarball": "https://example.invalid/dsh-3.tgz", "integrity": "sha512-AAAA"}},
			},
		}
		raw, _ := json.Marshal(payload)
		_, _ = w.Write(raw)
	}))
	defer registry.Close()
	env.cfg.HarnessRegistry = registry.URL
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	oldDownload, oldInstall := harnessDownloadTarball, harnessInstallPackage
	defer func() { harnessDownloadTarball, harnessInstallPackage = oldDownload, oldInstall }()
	harnessDownloadTarball = func(ctx context.Context, cfg Config, meta *harnessNPMVersion) (string, string, error) {
		dir := t.TempDir()
		path := filepath.Join(dir, "pkg.tgz")
		if err := os.WriteFile(path, []byte("fake-tarball"), 0o600); err != nil {
			return "", "", err
		}
		return path, dir, nil
	}
	harnessInstallPackage = func(ctx context.Context, cfg Config, tool, version, tarballPath, stageDir string) error {
		if _, err := os.Stat(tarballPath); err != nil {
			return err
		}
		writeHarnessScript(t, filepath.Join(stageDir, "bin", tool), version)
		return nil
	}
	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionUpgrade, "")
	if !res.OK || res.Version != "3.0.0" || res.Source != "registry" {
		t.Fatalf("registry upgrade = %+v", res)
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "3.0.0" {
		t.Fatalf("link version after upgrade = %q", got)
	}
	if !strings.Contains(redactHarnessError("Authorization: Bearer sk-secret123456 token=abc https://user:pass@example.test"), "***") {
		t.Fatal("redaction changed")
	}
	if strings.Contains(redactHarnessError("Authorization: Bearer sk-secret123456"), "sk-secret") {
		t.Fatal("redaction leaked secret")
	}
	_ = time.Second
}

func TestApplyHarnessVersionUpgradeHonorsExplicitVersion(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", "")
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{
			"name":      "@deepseek-ai/dsh",
			"dist-tags": map[string]string{"latest": "2.0.0"},
			"versions": map[string]any{
				"1.5.0": map[string]any{"version": "1.5.0", "dist": map[string]any{"tarball": "https://example.invalid/dsh-15.tgz", "integrity": "sha512-AAAA"}},
				"2.0.0": map[string]any{"version": "2.0.0", "dist": map[string]any{"tarball": "https://example.invalid/dsh-2.tgz", "integrity": "sha512-AAAA"}},
			},
		}
		raw, _ := json.Marshal(payload)
		_, _ = w.Write(raw)
	}))
	defer registry.Close()
	env.cfg.HarnessRegistry = registry.URL
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	oldDownload, oldInstall := harnessDownloadTarball, harnessInstallPackage
	defer func() { harnessDownloadTarball, harnessInstallPackage = oldDownload, oldInstall }()
	harnessDownloadTarball = func(ctx context.Context, cfg Config, meta *harnessNPMVersion) (string, string, error) {
		dir := t.TempDir()
		path := filepath.Join(dir, "pkg.tgz")
		if err := os.WriteFile(path, []byte("fake-tarball"), 0o600); err != nil {
			return "", "", err
		}
		return path, dir, nil
	}
	harnessInstallPackage = func(ctx context.Context, cfg Config, tool, version, tarballPath, stageDir string) error {
		writeHarnessScript(t, filepath.Join(stageDir, "bin", tool), version)
		return nil
	}
	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionUpgrade, "1.5.0")
	if !res.OK || res.Version != "1.5.0" || res.Source != "registry" {
		t.Fatalf("explicit update upgrade = %+v", res)
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "1.5.0" {
		t.Fatalf("link version after explicit upgrade = %q", got)
	}
	if res.Steps[0].Detail == "目标版本 1.5.0（最新版本）" {
		t.Fatalf("explicit upgrade incorrectly reported latest: %+v", res.Steps[0])
	}
	// Upgrade without a version still follows the latest dist-tag.
	res = applyHarnessVersion(context.Background(), cfg, tool, harnessActionUpgrade, "")
	if !res.OK || res.Version != "2.0.0" {
		t.Fatalf("latest upgrade = %+v", res)
	}
}

func TestHarnessStartupBannerAttentionAndCopy(t *testing.T) {
	unchangedItems := []HarnessStartupItem{
		{Tool: "dsh", Label: "DSH", Status: "unchanged", Tone: "ok"},
		{Tool: "codex", Label: "Codex", Status: "unchanged", Tone: "ok"},
		harnessStartupClaudeItem(),
	}
	cases := []struct {
		name string
		rec  *HarnessStartupRecord
		want bool
	}{
		{
			name: "no record hides banner",
			rec:  nil,
			want: false,
		},
		{
			name: "normal restart unchanged hides banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusUnchanged, Label: "已完成，无需变更",
				Summary: "已完成，无需变更", Items: unchangedItems,
			},
			want: false,
		},
		{
			name: "normal restart ok hides banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusOK, Label: "DSH 已补齐变更，Codex 已是最新",
				Summary: "已按确认范围自动补齐启动恢复所需的配置。",
				Items: []HarnessStartupItem{
					{Tool: "dsh", Label: "DSH", Status: "restored", Tone: "ok"},
					{Tool: "codex", Label: "Codex", Status: "unchanged", Tone: "ok"},
				},
			},
			want: false,
		},
		{
			name: "normal restart inherited success hides banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeInherited,
				Status: "success", Label: "已按环境变量恢复",
				Summary: "已按环境变量自动配置工具，Claude 的密钥未写入。",
				Items: []HarnessStartupItem{
					{Tool: "dsh", Label: "DSH", Status: "restored", Tone: "ok"},
					{Tool: "codex", Label: "Codex", Status: "restored", Tone: "ok"},
					harnessStartupClaudeItem(),
				},
			},
			want: false,
		},
		{
			name: "normal restart disabled mode skip hides banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeDisabled,
				Status: SyncReconcileStatusSkipped, Label: "已停用自动配置",
				Summary: "当前不会在启动时自动写入工具配置。",
			},
			want: false,
		},
		{
			name: "normal restart abnormal takeover skip shows banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusSkipped, Label: "已跳过：另一个入口持有运行锁",
				Summary: "另一个入口持有运行锁，当前不能同步工具配置。请等待另一个入口结束后重启服务。",
			},
			want: true,
		},
		{
			name: "normal restart failed shows banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeInherited,
				Status: "failed", Label: "恢复失败", Summary: "启动自动配置失败。",
			},
			want: true,
		},
		{
			name: "normal restart partial shows banner",
			rec: &HarnessStartupRecord{
				Trigger: "normal_restart", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusPartial, Label: "未完成：DSH 写入失败",
				Summary: "DSH 写入失败。请检查目录权限后重试。",
			},
			want: true,
		},
		{
			name: "container first start unchanged with manual sync skip shows banner",
			rec: &HarnessStartupRecord{
				Trigger: "container_first_start", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusUnchanged, Label: "已完成，无需变更",
				Summary: "已完成，无需变更", Items: unchangedItems,
			},
			want: true,
		},
		{
			name: "container first start restored shows banner",
			rec: &HarnessStartupRecord{
				Trigger: "container_first_start", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusOK, Label: "DSH 已补齐变更",
				Summary: "已按确认范围自动补齐启动恢复所需的配置。",
				Items: []HarnessStartupItem{
					{Tool: "dsh", Label: "DSH", Status: "restored", Tone: "ok"},
					harnessStartupClaudeItem(),
				},
			},
			want: true,
		},
		{
			name: "container first start partial shows banner",
			rec: &HarnessStartupRecord{
				Trigger: "container_first_start", Mode: ConnectionModeTakeover,
				Status: SyncReconcileStatusPartial, Label: "未完成：Codex 无法写入",
				Summary: "Codex 无法写入。请到配置同步页重新预览确认。",
			},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.rec.NeedsAttention(); got != tc.want {
				t.Fatalf("NeedsAttention() = %v, want %v for %+v", got, tc.want, tc.rec)
			}
			view := HarnessPageView{Startup: tc.rec}
			if got := view.ShowStartupBanner(); got != tc.want {
				t.Fatalf("ShowStartupBanner() = %v, want %v", got, tc.want)
			}
		})
	}

	rec := &HarnessStartupRecord{Label: "已完成，无需变更", Summary: " 已完成，无需变更 "}
	if got := rec.BannerTitle(); got != "已完成，无需变更" {
		t.Fatalf("BannerTitle = %q", got)
	}
	if got := rec.BannerSummary(); got != "" {
		t.Fatalf("BannerSummary repeated title: %q", got)
	}
	rec.Summary = "已核对已确认范围内的配置，没有需要写入的变更。"
	if got := rec.BannerSummary(); got != rec.Summary {
		t.Fatalf("BannerSummary = %q, want meaningful summary", got)
	}
}

func TestHarnessStartupBannerTemplateVisibility(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	render := func(record *HarnessStartupRecord) string {
		return executeTestPage(t, "harness", harnessPageData{
			Now: now,
			View: HarnessPageView{
				Container:   "容器 · ubuntu 可管理",
				MagpieState: ConnectionModeTakeover,
				MagpieLabel: "使用接管",
				Startup:     record,
			},
			CSRF: "csrf-test",
		})
	}
	assertBannerHidden := func(t *testing.T, html string) {
		t.Helper()
		for _, unwanted := range []string{`id="harness-startup-banner"`, `id="harness-startup-jump"`, `data-startup-record`} {
			if strings.Contains(html, unwanted) {
				t.Errorf("startup banner should be hidden but page contains %q", unwanted)
			}
		}
		for _, want := range []string{`id="harness-cards"`, `id="harness-startup-record"`, "启动记录"} {
			if !strings.Contains(html, want) {
				t.Errorf("page missing %q while banner hidden", want)
			}
		}
	}

	t.Run("normal restart unchanged hides entire banner", func(t *testing.T) {
		html := render(&HarnessStartupRecord{
			Trigger: "normal_restart", TriggerText: "普通重启", Mode: ConnectionModeTakeover,
			Status: SyncReconcileStatusUnchanged, Label: "已完成，无需变更", Summary: "已完成，无需变更",
			Items: []HarnessStartupItem{
				{Tool: "dsh", Label: "DSH", Status: "unchanged", Tone: "ok"},
				{Tool: "codex", Label: "Codex", Status: "unchanged", Tone: "ok"},
				harnessStartupClaudeItem(),
			},
		})
		assertBannerHidden(t, html)
		if strings.Contains(html, `<span>已完成，无需变更</span>`) || strings.Contains(html, `<p class="muted">已完成，无需变更</p>`) {
			t.Error("startup record repeated the duplicate summary copy")
		}
	})

	t.Run("no startup record hides banner", func(t *testing.T) {
		assertBannerHidden(t, render(nil))
	})

	t.Run("container first start manual sync shows banner without duplicate copy", func(t *testing.T) {
		html := render(&HarnessStartupRecord{
			Trigger: "container_first_start", TriggerText: "容器首次启动", Mode: ConnectionModeTakeover,
			Status: SyncReconcileStatusUnchanged, Label: "已完成，无需变更", Summary: "已完成，无需变更",
			Items: []HarnessStartupItem{
				{Tool: "dsh", Label: "DSH", Status: "unchanged", Tone: "ok"},
				{Tool: "codex", Label: "Codex", Status: "unchanged", Tone: "ok"},
				harnessStartupClaudeItem(),
			},
		})
		for _, want := range []string{`id="harness-startup-banner"`, `id="harness-startup-jump"`, "容器首次启动", "<strong>已完成，无需变更</strong>"} {
			if !strings.Contains(html, want) {
				t.Errorf("startup banner missing %q", want)
			}
		}
		if strings.Contains(html, `<span>已完成，无需变更</span>`) || strings.Contains(html, `<p class="muted">已完成，无需变更</p>`) {
			t.Error("startup banner rendered the same title and subtitle twice")
		}
	})

	t.Run("normal restart failed shows banner", func(t *testing.T) {
		html := render(&HarnessStartupRecord{
			Trigger: "normal_restart", TriggerText: "普通重启", Mode: ConnectionModeInherited,
			Status: "failed", Tone: "err", Label: "恢复失败", Summary: "启动自动配置失败。",
		})
		for _, want := range []string{`id="harness-startup-banner"`, `id="harness-startup-jump"`, "恢复失败", "启动自动配置失败。"} {
			if !strings.Contains(html, want) {
				t.Errorf("failed startup banner missing %q", want)
			}
		}
	})
}

func TestHarnessPageStartupBannerFromRecordFile(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	session := mustLogin(t, srv)
	cfg := env.cfg.withDefaults()

	writeHarnessStartupRecord(cfg, HarnessStartupRecord{
		Trigger: "normal_restart", TriggerText: "普通重启", Mode: ConnectionModeTakeover,
		Status: SyncReconcileStatusUnchanged, Label: "已完成，无需变更", Summary: "已完成，无需变更",
		Items: []HarnessStartupItem{
			{Tool: "dsh", Label: "DSH", Status: "unchanged", Tone: "ok"},
			{Tool: "codex", Label: "Codex", Status: "unchanged", Tone: "ok"},
			harnessStartupClaudeItem(),
		},
	})
	rec := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /harness = %d", rec.Code)
	}
	page := rec.Body.String()
	if strings.Contains(page, `id="harness-startup-banner"`) || strings.Contains(page, `id="harness-startup-jump"`) {
		t.Fatal("normal restart with no changes rendered the startup banner")
	}
	if got := strings.Count(page, `<article class="card harness-card"`); got != 3 {
		t.Fatalf("harness cards rendered = %d, want 3", got)
	}
	if !strings.Contains(page, `id="harness-startup-record"`) || !strings.Contains(page, "已完成，无需变更") {
		t.Fatal("collapsed startup record missing when banner is hidden")
	}

	writeHarnessStartupRecord(cfg, HarnessStartupRecord{
		Trigger: "container_first_start", TriggerText: "容器首次启动", Mode: ConnectionModeTakeover,
		Status: SyncReconcileStatusOK, Tone: "warn", Label: "DSH 已补齐变更", Summary: "DSH 已补齐变更",
		Items: []HarnessStartupItem{
			{Tool: "dsh", Label: "DSH", Status: "restored", Tone: "ok"},
			{Tool: "codex", Label: "Codex", Status: "unchanged", Tone: "ok"},
			harnessStartupClaudeItem(),
		},
	})
	rec = performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /harness = %d", rec.Code)
	}
	page = rec.Body.String()
	for _, want := range []string{`id="harness-startup-banner"`, `id="harness-startup-jump"`, "容器首次启动", "<strong>DSH 已补齐变更</strong>"} {
		if !strings.Contains(page, want) {
			t.Errorf("first-start banner missing %q", want)
		}
	}
	if strings.Contains(page, `<span>DSH 已补齐变更</span>`) || strings.Contains(page, `<p class="muted">DSH 已补齐变更</p>`) {
		t.Error("first-start banner repeated its title as subtitle")
	}
}

func TestStartupRestoreSummaryUsesLocalTimezone(t *testing.T) {
	previous := time.Local
	time.Local = time.FixedZone("CST", 8*60*60)
	defer func() { time.Local = previous }()

	got := startupRestoreSummary("2026-12-29T19:10:00Z", HarnessStartupItem{Status: "skipped"})
	if got != "03:10 · 启动时跳过" {
		t.Fatalf("startupRestoreSummary = %q, want local time %q", got, "03:10 · 启动时跳过")
	}
}
