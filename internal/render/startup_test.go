package render

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRunDetailedSkipsClaudeWhenAutoStartup(t *testing.T) {
	home := setupTest(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	userConfigPath := filepath.Join(home, ".claude.json")
	beforeSettings := readFile(t, settingsPath)
	beforeUserConfig := readFile(t, userConfigPath)
	beforeSettingsInfo, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeUserConfigInfo, err := os.Stat(userConfigPath)
	if err != nil {
		t.Fatal(err)
	}

	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.SkipClaude = true
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr

	result := RunDetailed(cfg)
	if !result.ClaudeSkipped {
		t.Fatal("RunDetailed did not report Claude as skipped")
	}
	if result.Failed() {
		t.Fatalf("unexpected render failure: %v stderr=%s", result.Warnings, stderr.String())
	}
	if !result.ModelsFetched {
		t.Fatal("RunDetailed did not report a successful model list fetch")
	}
	if len(result.Steps) != 2 || result.Steps[0].Name != "dsh" || !result.Steps[0].Success || result.Steps[1].Name != "Codex" || !result.Steps[1].Success {
		t.Fatalf("RunDetailed step results = %+v", result.Steps)
	}
	if after := readFile(t, settingsPath); after != beforeSettings {
		t.Fatalf("Claude settings changed during auto startup:\n%s", after)
	}
	if after := readFile(t, userConfigPath); after != beforeUserConfig {
		t.Fatalf("Claude user config changed during auto startup:\n%s", after)
	}
	settingsInfo, err := os.Stat(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	userConfigInfo, err := os.Stat(userConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if !settingsInfo.ModTime().Equal(beforeSettingsInfo.ModTime()) || !userConfigInfo.ModTime().Equal(beforeUserConfigInfo.ModTime()) {
		t.Fatal("Claude file mtime changed during auto startup")
	}
	if !strings.Contains(readFile(t, filepath.Join(home, ".codex", "config.toml")), testServer.URL) {
		t.Fatal("Codex configuration was not rendered")
	}
	if !strings.Contains(readFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml")), testServer.URL) {
		t.Fatal("DSH configuration was not rendered")
	}
}

func TestRunDetailedReportsWarningsAndLegacyExitStaysZero(t *testing.T) {
	setupTest(t)
	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.APIKey = "wrong-key"
	cfg.SkipClaude = true
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr

	result := RunDetailed(cfg)
	if !result.Failed() {
		t.Fatal("RunDetailed did not report model fetch warning as failure")
	}
	if result.ModelsFetched {
		t.Fatal("RunDetailed reported model fetch success after warning")
	}
	if len(result.Steps) != 2 || !result.Steps[0].Success || !result.Steps[1].Success {
		t.Fatalf("model fetch warning marked tool steps failed: %+v", result.Steps)
	}
	joined := strings.Join(result.Warnings, "\n")
	if !strings.Contains(joined, "could not fetch the model list") {
		t.Fatalf("warnings = %q", result.Warnings)
	}
	if code := Run(cfg); code != 0 {
		t.Fatalf("legacy Run exit code = %d, want 0", code)
	}
}

func TestRunDetailedStopsWhenContextCancelled(t *testing.T) {
	setupTest(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.SkipClaude = true
	cfg.Context = ctx
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr

	result := RunDetailed(cfg)
	if !result.Failed() {
		t.Fatal("cancelled render did not report failure")
	}
	if !strings.Contains(strings.Join(result.Warnings, "\n"), "context canceled") {
		t.Fatalf("warnings = %q", result.Warnings)
	}
}

func TestRunDetailedMarksWrittenIncompleteWhenStepWarnsButCompletes(t *testing.T) {
	home := setupTest(t)
	catalogPath := filepath.Join(home, ".codex", "models.json")
	if err := os.Remove(catalogPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.SkipClaude = true
	cfg.CodexPath = ""
	cfg.Env = buildTestEnv(map[string]string{"PATH": t.TempDir()})
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr

	first := RunDetailed(cfg)
	if len(first.Steps) != 2 {
		t.Fatalf("steps = %+v", first.Steps)
	}
	dsh, codex := first.Steps[0], first.Steps[1]
	if !dsh.Success || !dsh.Written {
		t.Fatalf("DSH step = %+v, want success and written", dsh)
	}
	if codex.Success || !codex.Written {
		t.Fatalf("Codex step = %+v, want not success but written", codex)
	}
	if !strings.Contains(codex.Error, "cannot update the Codex model catalog") {
		t.Fatalf("Codex step error = %q", codex.Error)
	}
	configPath := filepath.Join(home, ".codex", "config.toml")
	beforeInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeConfig := readFile(t, configPath)

	second := RunDetailed(cfg)
	if second.Failed() != true || len(second.Steps) != 2 || second.Steps[1].Success || !second.Steps[1].Written {
		t.Fatalf("retry result = %+v", second)
	}
	if second.Steps[1].Error != codex.Error {
		t.Fatalf("retry Codex error = %q, want %q", second.Steps[1].Error, codex.Error)
	}
	if after := readFile(t, configPath); after != beforeConfig {
		t.Fatalf("retry rewrote config.toml:\n%s", after)
	}
	afterInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatal("retry changed config.toml mtime")
	}

	// DSH half: an existing rendered configuration stays untouched when a
	// symlinked profile emits a warning, but the step still reports Written
	// across retries so startup does not treat it as never applied.
	dshFiles := []string{
		filepath.Join(home, ".dsh", "cordis.patch.yml"),
		filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"),
	}
	beforeContents := make(map[string]string, len(dshFiles))
	beforeModTimes := make(map[string]time.Time, len(dshFiles))
	for _, path := range dshFiles {
		beforeContents[path] = readFile(t, path)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		beforeModTimes[path] = info.ModTime()
	}
	outside := filepath.Join(t.TempDir(), "outside-profile")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(home, ".dsh", "profiles", "other")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	for attempt := 1; attempt <= 2; attempt++ {
		result := RunDetailed(cfg)
		if len(result.Steps) != 2 {
			t.Fatalf("DSH attempt %d steps = %+v", attempt, result.Steps)
		}
		dsh := result.Steps[0]
		if dsh.Success || !dsh.Written {
			t.Fatalf("DSH attempt %d step = %+v, want warning with written", attempt, dsh)
		}
		if !strings.Contains(dsh.Error, "skipping DSH profile") {
			t.Fatalf("DSH attempt %d error = %q, want skipped profile warning", attempt, dsh.Error)
		}
		if !result.Failed() {
			t.Fatalf("DSH attempt %d result did not fail on skipped profile warning", attempt)
		}
		for _, path := range dshFiles {
			if after := readFile(t, path); after != beforeContents[path] {
				t.Fatalf("DSH attempt %d rewrote %s:\n%s", attempt, path, after)
			}
			afterInfo, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if !afterInfo.ModTime().Equal(beforeModTimes[path]) {
				t.Fatalf("DSH attempt %d changed %s mtime", attempt, path)
			}
		}
	}
}

func TestRunDetailedLeavesWrittenFalseForFailedStep(t *testing.T) {
	home := setupTest(t)
	configPath := filepath.Join(home, ".codex", "config.toml")
	if err := os.Remove(configPath); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.MkdirAll(configPath, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.SkipClaude = true
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr

	result := RunDetailed(cfg)
	if len(result.Steps) != 2 {
		t.Fatalf("steps = %+v", result.Steps)
	}
	codex := result.Steps[1]
	if codex.Success || codex.Written {
		t.Fatalf("Codex step = %+v, want failure without written", codex)
	}
}

func TestRunDetailedLeavesWrittenFalseWhenSkippedProfileWritesNothing(t *testing.T) {
	home := setupTest(t)
	profileDir := filepath.Join(home, ".dsh", "profiles", "multica")
	if err := os.RemoveAll(profileDir); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside-profile")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "package.json"), []byte(`{"name":"outside-profile"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, profileDir); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	globalPatch := filepath.Join(home, ".dsh", "cordis.patch.yml")
	if err := os.Remove(globalPatch); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}

	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.SkipClaude = true
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr

	for attempt := 1; attempt <= 2; attempt++ {
		result := RunDetailed(cfg)
		if len(result.Steps) != 2 {
			t.Fatalf("attempt %d steps = %+v", attempt, result.Steps)
		}
		dsh := result.Steps[0]
		if dsh.Success || dsh.Written {
			t.Fatalf("attempt %d DSH step = %+v, want not success and not written", attempt, dsh)
		}
		if !strings.Contains(dsh.Error, "skipping DSH profile") {
			t.Fatalf("attempt %d DSH error = %q, want skipped profile warning", attempt, dsh.Error)
		}
		if !result.Failed() {
			t.Fatalf("attempt %d result did not fail on skipped profile warning", attempt)
		}
		if _, err := os.Lstat(globalPatch); !os.IsNotExist(err) {
			t.Fatalf("attempt %d created global patch despite skipped profile (err=%v)", attempt, err)
		}
	}
}
