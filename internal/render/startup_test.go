package render

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
