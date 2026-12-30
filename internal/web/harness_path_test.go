package web

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDaemonEnvironmentInjectsUnifiedHarnessPATHAndManagedClaude(t *testing.T) {
	home := t.TempDir()
	harnessDir := filepath.Join(home, ".local", "share", "multica-harness")
	managedClaude := filepath.Join(harnessDir, "bin", "claude")
	writeHarnessScript(t, managedClaude, "2.1.0")
	localBin := filepath.Join(home, ".local", "bin")
	npmGlobal := filepath.Join(home, ".npm-global", "bin")
	npmPrefix := filepath.Join(home, "npm-prefix")
	for _, dir := range []string{localBin, npmGlobal, filepath.Join(npmPrefix, "bin")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{
		Home:             home,
		HarnessDir:       harnessDir,
		CodexWrapperPath: "/opt/wrappers/multica-codex-wrapper",
		DSHWrapperPath:   "/opt/wrappers/multica-dsh-wrapper",
		Environ: func() []string {
			return []string{
				"PATH=/host/custom/bin:/usr/bin:/bin",
				"HOME=" + home,
				"NPM_CONFIG_PREFIX=" + npmPrefix,
				"MULTICA_CLAUDE_PATH=/host/old/claude",
				"MULTICA_TOKEN=secret",
			}
		},
	}
	target, err := ParseCredentialTarget("https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	env := daemonEnvironment(cfg, ConnectionModeInherited, target)
	pathValue := environmentValue(env, "PATH")
	parts := filepath.SplitList(pathValue)
	harnessBin := filepath.Join(harnessDir, "bin")
	if len(parts) == 0 || parts[0] != harnessBin {
		t.Fatalf("PATH does not start with harness bin: %q", pathValue)
	}
	indexOf := func(want string) int {
		for i, part := range parts {
			if part == want {
				return i
			}
		}
		return -1
	}
	customIndex := indexOf("/host/custom/bin")
	usrIndex := indexOf("/usr/bin")
	if customIndex < 0 || usrIndex < 0 || customIndex > usrIndex {
		t.Fatalf("host PATH order was not preserved: %q", pathValue)
	}
	for _, want := range []string{localBin, npmGlobal, filepath.Join(npmPrefix, "bin"), "/usr/bin", "/bin"} {
		if indexOf(want) < 0 {
			t.Fatalf("PATH missing %q: %q", want, pathValue)
		}
	}
	if got := environmentValue(env, "MULTICA_CLAUDE_PATH"); got != managedClaude {
		t.Fatalf("MULTICA_CLAUDE_PATH = %q, want managed %q; env=%v", got, managedClaude, env)
	}
	if joined := strings.Join(env, "\n"); strings.Contains(joined, "/host/old/claude") {
		t.Fatalf("inherited MULTICA_CLAUDE_PATH was not stripped: %v", env)
	}

	// Without a managed Claude install, Native keeps the host claude by leaving
	// MULTICA_CLAUDE_PATH unset (and still strips any inherited override).
	if err := os.Remove(managedClaude); err != nil {
		t.Fatal(err)
	}
	env = daemonEnvironment(cfg, ConnectionModeTakeover, target)
	if got := environmentValue(env, "MULTICA_CLAUDE_PATH"); got != "" {
		t.Fatalf("MULTICA_CLAUDE_PATH = %q without managed claude: %v", got, env)
	}
	if joined := strings.Join(env, "\n"); strings.Contains(joined, "/host/old/claude") {
		t.Fatalf("inherited MULTICA_CLAUDE_PATH survived without managed claude: %v", env)
	}
	if got := environmentValue(env, "PATH"); !strings.HasPrefix(got, harnessBin+string(os.PathListSeparator)) {
		t.Fatalf("PATH lost harness bin after claude removed: %q", got)
	}
}

func TestWrapperFindsManagedCodexAndDSHUnderHarnessPATH(t *testing.T) {
	home := t.TempDir()
	harnessDir := filepath.Join(home, ".local", "share", "multica-harness")
	wrapperDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(wrapperDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{"codex", "dsh"} {
		writeHarnessScript(t, filepath.Join(harnessDir, "bin", tool), tool+" 1.0.0")
	}
	oldDir := t.TempDir()
	for _, tool := range []string{"codex", "dsh"} {
		writeHarnessScript(t, filepath.Join(oldDir, tool), tool+" 0.9.0")
	}
	cfg := Config{
		Home:             home,
		HarnessDir:       harnessDir,
		CodexWrapperPath: filepath.Join(wrapperDir, "multica-codex-wrapper"),
		DSHWrapperPath:   filepath.Join(wrapperDir, "multica-dsh-wrapper"),
		Environ: func() []string {
			return []string{
				"HOME=" + home,
				"PATH=" + oldDir + ":/usr/bin:/bin",
			}
		},
	}
	target, _ := ParseCredentialTarget("https://example.test")
	daemonEnv := daemonEnvironment(cfg, ConnectionModeInherited, target)
	for _, tool := range []string{"codex", "dsh"} {
		self := cfg.CodexWrapperPath
		if tool == "dsh" {
			self = cfg.DSHWrapperPath
		}
		writeHarnessScript(t, self, "wrapper")
		want := filepath.Join(harnessDir, "bin", tool)
		found, argv, childEnv, err := prepareToolWrapper(tool, []string{"--version"}, daemonEnv, nil, self)
		if err != nil {
			t.Fatalf("%s wrapper under daemon env: %v", tool, err)
		}
		if found != want || argv[0] != want {
			t.Fatalf("%s wrapper selected %q (argv %v), want managed %q", tool, found, argv, want)
		}
		childPath := environmentValue(childEnv, "PATH")
		if !strings.HasPrefix(childPath, filepath.Dir(want)+string(os.PathListSeparator)) {
			t.Fatalf("%s child PATH lost harness bin first: %q", tool, childPath)
		}
		// The wrapper also normalizes its own environment when launched without
		// the daemon's injected PATH (for example from a legacy task process).
		oldEnv := []string{"HOME=" + home, "PATH=" + oldDir + ":/usr/bin:/bin"}
		found, _, _, err = prepareToolWrapper(tool, []string{"--version"}, oldEnv, nil, self)
		if err != nil || found != want {
			t.Fatalf("%s wrapper without daemon PATH selected %q err=%v, want %q", tool, found, err, want)
		}
	}
}

func TestHarnessDaemonRuntimeDiscoverySummaryAndMismatch(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	isolatedHome := env.cfg.Home
	env.cfg.Environ = func() []string {
		return []string{
			"HOME=" + isolatedHome,
			"PATH=/usr/bin:/bin",
		}
	}
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	selection, err := readHarnessSelection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	claudeTool, _ := harnessToolByID("claude")
	claudeView := buildHarnessToolView(cfg, selection, claudeTool)
	oldClaude := filepath.Join(cfg.Home, ".npm-global", "bin", "claude")
	writeHarnessScript(t, oldClaude, "2.1.337")
	oldDaemonEnv := []string{
		"HOME=" + cfg.Home,
		"PATH=" + filepath.Join(cfg.Home, ".npm-global", "bin") + ":/usr/bin:/bin",
	}
	status := sanitizedDaemonStatus{Agents: []string{"claude", "codex"}}

	mismatch := buildHarnessDaemonRuntime(cfg, claudeTool, claudeView, selection, status, true, true, oldDaemonEnv)
	if !mismatch.Mismatch || !mismatch.NeedsRestart || !mismatch.ShowWarning() {
		t.Fatalf("old host claude was not flagged: %+v", mismatch)
	}
	if mismatch.Path != oldClaude || mismatch.Version != "2.1.337" {
		t.Fatalf("actual discovery = %q version %q, want %q / 2.1.337", mismatch.Path, mismatch.Version, oldClaude)
	}
	if mismatch.ExpectedPath != claudeView.CLIPath || mismatch.StatusLabel() != "发现路径不一致" || mismatch.StatusTone() != "warn" {
		t.Fatalf("mismatch labels/paths = %+v", mismatch)
	}
	if !strings.Contains(mismatch.Message, "不一致") || !strings.Contains(mismatch.Message, "2.1.337") {
		t.Fatalf("mismatch message unclear: %q", mismatch.Message)
	}
	if !strings.Contains(mismatch.Hint, "重启 daemon") {
		t.Fatalf("mismatch hint missing restart guidance: %q", mismatch.Hint)
	}

	target, _ := ParseCredentialTarget("https://example.test")
	fixedDaemonEnv := daemonEnvironment(cfg, ConnectionModeInherited, target)
	matched := buildHarnessDaemonRuntime(cfg, claudeTool, claudeView, selection, status, true, true, fixedDaemonEnv)
	if matched.Mismatch || matched.NeedsRestart || !matched.Registered {
		t.Fatalf("managed claude env still flagged: %+v", matched)
	}
	if matched.Path != claudeView.CLIPath || matched.Version != "1.0.0" || matched.StatusLabel() != "已发现" || matched.StatusTone() != "ok" {
		t.Fatalf("matched discovery = %+v", matched)
	}

	unregistered := buildHarnessDaemonRuntime(cfg, claudeTool, claudeView, selection, sanitizedDaemonStatus{Agents: []string{"codex"}}, true, true, fixedDaemonEnv)
	if unregistered.Mismatch || !unregistered.NeedsRestart || unregistered.StatusLabel() != "未注册为运行时" {
		t.Fatalf("unregistered runtime summary = %+v", unregistered)
	}
	if !strings.Contains(unregistered.Message, "尚未将该工具注册为运行时") {
		t.Fatalf("unregistered message = %q", unregistered.Message)
	}

	stopped := buildHarnessDaemonRuntime(cfg, claudeTool, claudeView, selection, sanitizedDaemonStatus{}, false, false, nil)
	if stopped.DaemonRunning || stopped.Mismatch || stopped.NeedsRestart || stopped.StatusLabel() != "daemon 未运行" {
		t.Fatalf("stopped daemon summary = %+v", stopped)
	}

	// Codex/DSH resolve through their wrappers under the daemon PATH.
	codexTool, _ := harnessToolByID("codex")
	codexView := buildHarnessToolView(cfg, selection, codexTool)
	codexSummary := buildHarnessDaemonRuntime(cfg, codexTool, codexView, selection, status, true, true, fixedDaemonEnv)
	if codexSummary.Mismatch || codexSummary.NeedsRestart || !codexSummary.Registered || codexSummary.Path != codexView.CLIPath {
		t.Fatalf("codex discovery = %+v", codexSummary)
	}
}

func TestHarnessDaemonRuntimeUnmanagedHostClaudeIsNotMismatch(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		Home:       home,
		HarnessDir: filepath.Join(home, ".local", "share", "multica-harness"),
		Environ: func() []string {
			return []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		},
		RunCommand: harnessTestRunCommand,
	}.withDefaults()
	oldClaude := filepath.Join(home, ".npm-global", "bin", "claude")
	writeHarnessScript(t, oldClaude, "2.1.337")
	selection := emptyHarnessSelection()
	tool, _ := harnessToolByID("claude")
	view := buildHarnessToolView(cfg, selection, tool)
	view.DaemonRuntime = buildHarnessDaemonRuntime(cfg, tool, view, selection, sanitizedDaemonStatus{Agents: []string{"claude"}}, true, true, []string{
		"HOME=" + home,
		"PATH=" + filepath.Join(home, ".npm-global", "bin") + ":/usr/bin:/bin",
	})
	if view.DaemonRuntime.Mismatch || view.DaemonRuntime.NeedsRestart {
		t.Fatalf("unmanaged host claude should not be flagged as mismatch: %+v", view.DaemonRuntime)
	}
	if view.DaemonRuntime.Path != oldClaude || view.DaemonRuntime.Version != "2.1.337" || view.DaemonRuntime.StatusLabel() != "已发现" {
		t.Fatalf("unmanaged host claude discovery = %+v", view.DaemonRuntime)
	}
}

func TestHarnessDaemonRuntimeTemplateShowsDiscoveryStatusAndRestart(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	baseTool := HarnessToolView{
		ID: "claude", Name: "Claude Code", Package: "@anthropic-ai/claude-code",
		Executable: true, ExecutableText: "可执行",
		CLIPath:       "/home/u/.local/share/multica-harness/bin/claude",
		CLIDisplay:    "~/.local/share/multica-harness/bin/claude",
		TaskEntry:     "/home/u/.local/share/multica-harness/bin/claude",
		TaskEntryText: "~/.local/share/multica-harness/bin/claude · 直接调用",
		DaemonRuntime: HarnessDaemonRuntimeView{
			DaemonRunning: true, Checked: true, Registered: true,
			Path: "/home/u/.npm-global/bin/claude", PathDisplay: "~/.npm-global/bin/claude", Version: "2.1.337",
			ExpectedPath:    "/home/u/.local/share/multica-harness/bin/claude",
			ExpectedDisplay: "~/.local/share/multica-harness/bin/claude",
			Mismatch:        true, NeedsRestart: true,
			Message: "daemon 实际发现 ~/.npm-global/bin/claude（2.1.337），与卡片受管入口 ~/.local/share/multica-harness/bin/claude 不一致。",
			Hint:    "重启 daemon 后重新探测任务入口；正在运行的任务可能中断。",
		},
	}
	writable := executeTestPage(t, "harness", harnessPageData{
		View: HarnessPageView{Tools: []HarnessToolView{baseTool}}, Now: now,
	})
	assertHarnessCardHasNoPathSection(t, harnessCardMarkup(t, writable, "claude"), "claude")
	detail := harnessDetailPanel(t, writable, "claude")
	for _, want := range []string{
		`data-harness-detail-daemon="claude"`, "任务发现状态", "发现路径不一致",
		`data-harness-daemon-warning`, "~/.npm-global/bin/claude", "2.1.337", "受管入口",
		"~/.local/share/multica-harness/bin/claude", "重启 daemon 生效",
		`data-harness-daemon-restart="claude"`,
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("detail drawer missing %q:\n%s", want, detail)
		}
	}
	if strings.Contains(writable, "data-harness-daemon-runtime=") {
		t.Fatal("main card still renders daemon runtime path attributes")
	}
	if strings.Contains(writable, `data-harness-daemon-restart="claude" disabled`) {
		t.Fatal("writable harness page disabled daemon restart")
	}

	readonly := executeTestPage(t, "harness", harnessPageData{
		View: HarnessPageView{Tools: []HarnessToolView{baseTool}, ReadOnly: true}, Now: now,
	})
	if !strings.Contains(readonly, `data-readonly="true"`) {
		t.Fatal("readonly harness page missing data-readonly")
	}
	if !strings.Contains(readonly, `data-harness-daemon-restart="claude" disabled`) {
		t.Fatal("readonly harness page did not disable daemon restart")
	}
	if !strings.Contains(readonly, "当前只读，无法重启 daemon") {
		t.Fatal("readonly harness page missing readonly hint")
	}

	healthyTool := baseTool
	healthyTool.DaemonRuntime = HarnessDaemonRuntimeView{
		DaemonRunning: true, Checked: true, Registered: true,
		Path: baseTool.CLIPath, PathDisplay: baseTool.CLIDisplay, Version: "2.1.0",
		ExpectedPath: baseTool.CLIPath, ExpectedDisplay: baseTool.CLIDisplay,
	}
	healthy := executeTestPage(t, "harness", harnessPageData{
		View: HarnessPageView{Tools: []HarnessToolView{healthyTool}}, Now: now,
	})
	healthyDetail := harnessDetailPanel(t, healthy, "claude")
	if !strings.Contains(healthyDetail, "已发现") || !strings.Contains(healthyDetail, "受管入口") {
		t.Fatal("healthy detail drawer missing discovery success status")
	}
	if strings.Contains(healthy, "data-harness-daemon-warning") || strings.Contains(healthy, "data-harness-daemon-restart=") {
		t.Fatal("healthy harness page rendered restart warning")
	}
}

func harnessCardMarkup(t *testing.T, page, toolID string) string {
	t.Helper()
	marker := `data-harness-tool="` + toolID + `"`
	start := strings.Index(page, marker)
	if start < 0 {
		t.Fatalf("page missing card for %s", toolID)
	}
	rest := page[start:]
	cardEnd := strings.Index(rest, "</article>")
	if cardEnd < 0 {
		t.Fatalf("card for %s has no closing article", toolID)
	}
	return rest[:cardEnd]
}

func harnessDetailPanel(t *testing.T, page, toolID string) string {
	t.Helper()
	marker := `data-harness-detail-panel="` + toolID + `"`
	start := strings.Index(page, marker)
	if start < 0 {
		t.Fatalf("page missing detail panel for %s", toolID)
	}
	rest := page[start:]
	searchFrom := len(marker)
	if next := strings.Index(rest[searchFrom:], `data-harness-detail-panel="`); next >= 0 {
		return rest[:searchFrom+next]
	}
	if end := strings.Index(rest, "</dialog>"); end >= 0 {
		return rest[:end]
	}
	return rest
}

func assertHarnessCardHasNoPathSection(t *testing.T, card, toolID string) {
	t.Helper()
	for _, forbidden := range []string{
		`harness-path-section`,
		"运行与配置路径",
		"data-harness-daemon-runtime",
		"data-harness-daemon-warning",
		"data-harness-daemon-restart",
		"任务入口",
		"配置文件",
		"<dt>CLI",
	} {
		if strings.Contains(card, forbidden) {
			t.Errorf("%s main card still renders path section content %q:\n%s", toolID, forbidden, card)
		}
	}
}

func TestHarnessMainCardsHidePathSectionAndDetailDrawerKeepsPaths(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	tools := []HarnessToolView{
		{
			ID: "dsh", Name: "DSH", Package: "@deepseek-ai/dsh", InstallSource: "镜像预装",
			InitialVersion: "0.2.0", CurrentVersion: "0.2.2-rc.5", LatestVersion: "0.3.0", PreviousVersion: "0.2.1",
			LatestKnown: true, Executable: true, ExecutableText: "可执行", Direct: false,
			CLIPath:       "/home/u/.local/share/multica-harness/bin/dsh",
			CLIDisplay:    "~/.local/share/multica-harness/bin/dsh",
			TaskEntry:     "/home/u/.local/bin/multica-dsh-wrapper",
			TaskEntryText: "~/.local/bin/multica-dsh-wrapper",
			DaemonRuntime: HarnessDaemonRuntimeView{
				DaemonRunning: true, Checked: true, Registered: true,
				Path: "/home/u/.local/share/multica-harness/bin/dsh", PathDisplay: "~/.local/share/multica-harness/bin/dsh",
				Version: "0.2.2-rc.5", ExpectedDisplay: "~/.local/share/multica-harness/bin/dsh",
			},
			Files: []HarnessFileView{
				{Display: "~/.dsh/profiles/multica/cordis.patch.yml", Exists: true},
				{Display: "~/.dsh/cordis.patch.yml", Exists: false, Missing: true},
			},
			Summary: HarnessConfigSummary{ManagedModels: 3, MCPCount: 2, DefaultModel: "gpt-5", Gateway: "gateway", KeyStatus: "任务密钥可用"},
			Dependencies: []HarnessDependencyView{
				{Name: "node", State: harnessDepStateOK, Available: true, Display: "~/.local/bin/node", Version: "24.0.0"},
				{Name: "pnpm", State: harnessDepStateOK, Available: true, Display: "~/.local/bin/pnpm", Version: "12.31.0"},
			},
		},
		{
			ID: "codex", Name: "Codex", Package: "@openai/codex", InstallSource: "镜像预装",
			InitialVersion: "0.179.0", CurrentVersion: "0.180.0", LatestVersion: "0.181.0", PreviousVersion: "0.179.0",
			LatestKnown: true, Executable: true, ExecutableText: "可执行", Direct: false,
			CLIPath:       "/home/u/.local/share/multica-harness/bin/codex",
			CLIDisplay:    "~/.local/share/multica-harness/bin/codex",
			TaskEntry:     "/home/u/.local/bin/multica-codex-wrapper",
			TaskEntryText: "~/.local/bin/multica-codex-wrapper",
			DaemonRuntime: HarnessDaemonRuntimeView{
				DaemonRunning: true, Checked: true, Registered: true,
				Path: "/home/u/.local/share/multica-harness/bin/codex", PathDisplay: "~/.local/share/multica-harness/bin/codex",
				Version: "0.180.0", ExpectedDisplay: "~/.local/share/multica-harness/bin/codex",
			},
			Files: []HarnessFileView{
				{Display: "~/.codex/config.toml", Exists: true},
				{Display: "~/.codex/models.json", Exists: true},
			},
			Summary: HarnessConfigSummary{ManagedModels: 3, MCPCount: 2, DefaultModel: "gpt-5", Gateway: "gateway", KeyStatus: "任务密钥可用"},
		},
		{
			ID: "claude", Name: "Claude Code", Package: "@anthropic-ai/claude-code", InstallSource: "镜像预装",
			InitialVersion: "2.1.350", CurrentVersion: "2.1.358", LatestVersion: "2.1.360", PreviousVersion: "2.1.350",
			LatestKnown: true, Executable: true, ExecutableText: "可执行", Direct: true,
			CLIPath:       "/home/u/.local/share/multica-harness/bin/claude",
			CLIDisplay:    "~/.local/share/multica-harness/bin/claude",
			TaskEntry:     "/home/u/.local/share/multica-harness/bin/claude",
			TaskEntryText: "~/.local/share/multica-harness/bin/claude · 直接调用",
			DaemonRuntime: HarnessDaemonRuntimeView{
				DaemonRunning: true, Checked: true, Registered: true,
				Path: "/home/u/.local/share/multica-harness/bin/claude", PathDisplay: "~/.local/share/multica-harness/bin/claude",
				Version: "2.1.358", ExpectedDisplay: "~/.local/share/multica-harness/bin/claude",
			},
			Files: []HarnessFileView{
				{Display: "~/.claude/settings.json", Exists: true},
				{Display: "~/.claude.json", Exists: true},
			},
			Summary: HarnessConfigSummary{ManagedModels: 3, MCPCount: 2, DefaultModel: "claude-sonnet", Gateway: "gateway", KeyStatus: "文件凭据已写入"},
		},
	}

	page := executeTestPage(t, "harness", harnessPageData{
		View: HarnessPageView{Tools: tools}, Now: now,
	})
	for _, tool := range tools {
		card := harnessCardMarkup(t, page, tool.ID)
		assertHarnessCardHasNoPathSection(t, card, tool.ID)
		for _, forbidden := range []string{
			tool.CLIDisplay,
			tool.TaskEntryDisplay(),
		} {
			if forbidden != "" && strings.Contains(card, forbidden) {
				t.Errorf("%s card still renders path %q:\n%s", tool.ID, forbidden, card)
			}
		}
		for _, file := range tool.Files {
			if strings.Contains(card, file.Display) {
				t.Errorf("%s card still renders config file %q:\n%s", tool.ID, file.Display, card)
			}
		}
		for _, want := range []string{
			`data-harness-exec="` + tool.ID + `"`,
			`data-harness-current="` + tool.ID + `">` + tool.CurrentVersion,
			`data-harness-upgrade="` + tool.ID + `" data-version="` + tool.LatestVersion + `"`,
			`data-harness-manage="` + tool.ID + `" data-mode="all">其他版本`,
			`data-harness-detail="` + tool.ID + `"`,
			"配置摘要",
		} {
			if !strings.Contains(card, want) {
				t.Errorf("%s main card missing %q:\n%s", tool.ID, want, card)
			}
		}
		if strings.Contains(card, "未安装") {
			t.Errorf("%s installed card rendered 未安装:\n%s", tool.ID, card)
		}

		detail := harnessDetailPanel(t, page, tool.ID)
		for _, want := range []string{
			`data-harness-detail-panel="` + tool.ID + `"`,
			"完整调用链", "CLI 入口", `<code>` + tool.CLIDisplay + `</code>`,
			"任务入口", `<code>` + tool.TaskEntryDisplay() + `</code>`,
			"任务发现状态", `data-harness-detail-daemon="` + tool.ID + `"`,
			"已发现", "实际发现", `<code>` + tool.DaemonRuntime.PathDisplay + `</code>`,
			"受管入口", `<code>` + tool.DaemonRuntime.ExpectedDisplay + `</code>`,
			"配置文件", `<ul class="harness-detail-files">`,
		} {
			if !strings.Contains(detail, want) {
				t.Errorf("%s detail drawer missing %q:\n%s", tool.ID, want, detail)
			}
		}
		for _, dep := range tool.Dependencies {
			if !strings.Contains(detail, `data-harness-detail-dep="`+dep.Name+`"`) ||
				!strings.Contains(detail, dep.Name+" 检查") {
				t.Errorf("%s detail drawer missing dependency %q:\n%s", tool.ID, dep.Name, detail)
			}
		}
		for _, file := range tool.Files {
			if !strings.Contains(detail, `<code>`+file.Display+`</code>`) {
				t.Errorf("%s detail drawer missing config file %q:\n%s", tool.ID, file.Display, detail)
			}
		}
		if tool.ID == "dsh" && !strings.Contains(detail, "文件缺失") {
			t.Errorf("dsh detail drawer lost missing config tag:\n%s", detail)
		}
		if tool.Direct {
			if !strings.Contains(detail, "直接执行") {
				t.Errorf("direct %s detail drawer missing 直接执行:\n%s", tool.ID, detail)
			}
		} else if !strings.Contains(detail, ">wrapper<") {
			t.Errorf("%s detail drawer missing wrapper marker:\n%s", tool.ID, detail)
		}
	}

	uninstalled := make([]HarnessToolView, len(tools))
	copy(uninstalled, tools)
	for i := range uninstalled {
		uninstalled[i].InitialVersion = ""
		uninstalled[i].CurrentVersion = ""
		uninstalled[i].LatestVersion = ""
		uninstalled[i].PreviousVersion = ""
		uninstalled[i].LatestKnown = false
		uninstalled[i].Executable = false
		uninstalled[i].ExecutableText = "未安装"
		uninstalled[i].DaemonRuntime = HarnessDaemonRuntimeView{
			DaemonRunning: true, Checked: true, NotInstalled: true,
		}
	}
	uninstalledPage := executeTestPage(t, "harness", harnessPageData{
		View: HarnessPageView{Tools: uninstalled}, Now: now,
	})
	for _, tool := range uninstalled {
		card := harnessCardMarkup(t, uninstalledPage, tool.ID)
		assertHarnessCardHasNoPathSection(t, card, tool.ID)
		for _, forbidden := range []string{tool.CLIDisplay, tool.TaskEntryDisplay()} {
			if forbidden != "" && strings.Contains(card, forbidden) {
				t.Errorf("uninstalled %s card still renders path %q:\n%s", tool.ID, forbidden, card)
			}
		}
		for _, file := range tool.Files {
			if strings.Contains(card, file.Display) {
				t.Errorf("uninstalled %s card still renders config file %q:\n%s", tool.ID, file.Display, card)
			}
		}
		for _, want := range []string{
			`data-harness-exec="` + tool.ID + `"`,
			`data-harness-current="` + tool.ID + `">未安装</strong>`,
			`data-harness-manage="` + tool.ID + `">管理版本</button>`,
			`data-harness-detail="` + tool.ID + `"`,
		} {
			if !strings.Contains(card, want) {
				t.Errorf("uninstalled %s card missing %q:\n%s", tool.ID, want, card)
			}
		}
		if strings.Contains(card, `data-harness-upgrade="`) {
			t.Errorf("uninstalled %s card should not offer upgrade:\n%s", tool.ID, card)
		}
		detail := harnessDetailPanel(t, uninstalledPage, tool.ID)
		for _, want := range []string{
			"完整调用链", "CLI 入口", `<code>` + tool.CLIDisplay + `</code>`,
			"任务入口", `<code>` + tool.TaskEntryDisplay() + `</code>`,
			"未安装", "配置文件",
		} {
			if !strings.Contains(detail, want) {
				t.Errorf("uninstalled %s detail drawer missing %q:\n%s", tool.ID, want, detail)
			}
		}
		for _, file := range tool.Files {
			if !strings.Contains(detail, `<code>`+file.Display+`</code>`) {
				t.Errorf("uninstalled %s detail drawer missing config file %q:\n%s", tool.ID, file.Display, detail)
			}
		}
	}
}

func TestParseDaemonAgentsAllowlist(t *testing.T) {
	raw := json.RawMessage(`["claude", "codex", {"provider":"dsh"}, {"name":"bad name"}, {"id":"../etc"}, "claude"]`)
	got := parseDaemonAgents(raw)
	want := []string{"claude", "codex", "dsh"}
	if len(got) != len(want) {
		t.Fatalf("parseDaemonAgents = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parseDaemonAgents = %v, want %v", got, want)
		}
	}
}

func TestVerifyHarnessTaskEntryChecksBinSymlinkTarget(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	// A version directory whose script reports the target version, but the
	// managed bin symlink still points at another version: the link check must
	// fail even though the version probe would succeed.
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "2.0.0", "bin", "dsh"), "3.0.0")
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "3.0.0", "bin", "dsh"), "3.0.0")
	link := harnessLinkPath(cfg, "dsh")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(harnessToolBin(cfg, "dsh", "2.0.0"), link); err != nil {
		t.Fatal(err)
	}
	if err := verifyHarnessBinLink(cfg, "dsh", "2.0.0"); err != nil {
		t.Fatalf("matching bin symlink rejected: %v", err)
	}
	err := verifyHarnessTaskEntry(cfg, tool, "3.0.0")
	if err == nil {
		t.Fatal("wrong bin symlink target accepted")
	}
	if !strings.Contains(err.Error(), "软链") || !strings.Contains(err.Error(), "3.0.0") {
		t.Fatalf("wrong symlink error unclear: %v", err)
	}
}

func TestStandaloneSystemdTemplatesIncludeHarnessBin(t *testing.T) {
	wantLine := "Environment=PATH=@HARNESS_BIN@:@BIN_DIR@:/usr/local/bin:/usr/bin:/bin"
	for _, name := range []string{"multica-daemon@.service", "multica-web.service"} {
		raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "systemd", name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !strings.Contains(string(raw), wantLine) {
			t.Errorf("%s missing unified Harness PATH line", name)
		}
	}
	installer, err := os.ReadFile(filepath.Join("..", "..", "scripts", "install-standalone.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HARNESS_BIN=\"$HARNESS_DIR/bin\"", "s|@HARNESS_BIN@|$hb|g"} {
		if !strings.Contains(string(installer), want) {
			t.Errorf("install-standalone.sh missing %q", want)
		}
	}
}
