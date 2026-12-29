package render

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func syncPlanConfig(t *testing.T, home string) Config {
	t.Helper()
	cfg := LoadConfig()
	cfg.BaseURL = testServer.URL
	cfg.APIKey = testKey
	cfg.Home = home
	cfg.DshHome = filepath.Join(home, ".dsh")
	cfg.CodexHome = filepath.Join(home, ".codex")
	cfg.Stdout = &bytes.Buffer{}
	cfg.Stderr = &bytes.Buffer{}
	return cfg
}

func syncModels(t *testing.T) []Model {
	t.Helper()
	models := []Model{{ID: testDefault}, {ID: "user/current"}}
	return models
}

func syncInput(targets, contents []string, changeDefault bool) PlanInput {
	return PlanInput{
		Targets:       targets,
		Contents:      contents,
		Models:        nil,
		DefaultModel:  testDefault,
		ChangeDefault: changeDefault,
	}
}

func TestPlanWritesNothingAndSummarizesChanges(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	before := takeSnapshot(t, home)
	beforeInfo, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	clearSeen()
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	after := takeSnapshot(t, home)
	if !snapshotsEqual(before, after) {
		t.Fatal("Plan modified files or mtimes")
	}
	afterInfo, err := os.ReadDir(home)
	if err != nil {
		t.Fatal(err)
	}
	if len(afterInfo) != len(beforeInfo) {
		t.Fatal("Plan created entries in HOME")
	}
	if seen := seenRequests(); len(seen) != 0 {
		t.Fatalf("Plan contacted the gateway: %v", seen)
	}
	if len(plan.Targets) != 3 {
		t.Fatalf("targets = %+v", plan.Targets)
	}
	for _, target := range plan.Targets {
		if target.Blocked {
			t.Fatalf("target %s unexpectedly blocked: %+v", target.Tool, target.Refusals)
		}
		if target.ChangedFiles == 0 {
			t.Fatalf("target %s had no changes", target.Tool)
		}
		foundRows := false
		for _, file := range target.Files {
			if file.Changed && len(file.Rows) > 0 {
				foundRows = true
			}
			for _, row := range file.Rows {
				if (row.Old != "" || row.New != "") && !strings.Contains(row.Label, "网关地址") {
					t.Fatalf("non-gateway row carried old/new values: %+v", row)
				}
			}
		}
		if !foundRows {
			t.Fatalf("target %s has no diff rows: %+v", target.Tool, target.Files)
		}
	}
	if plan.KeyStatus != "available" {
		t.Fatalf("key status = %q, want available", plan.KeyStatus)
	}
	if plan.FileFingerprint() == "" {
		t.Fatal("empty file fingerprint")
	}
}

func TestPlanDoesNotLeakCredentials(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	cfg.Env = buildTestEnv(map[string]string{"MAGPIE_API_KEY": testKey})
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	raw, err := json.Marshal(struct {
		Targets  []TargetPlan `json:"targets"`
		Warnings []string     `json:"warnings"`
	}{plan.Targets, plan.Warnings})
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, secret := range []string{testKey, "old-token", "sk-old-plaintext-token"} {
		if strings.Contains(text, secret) {
			t.Fatalf("plan JSON leaked %q: %s", secret, text)
		}
	}
	secretRows := 0
	for _, target := range plan.Targets {
		for _, file := range target.Files {
			for _, row := range file.Rows {
				if row.Secret {
					secretRows++
					if row.Old != "" {
						t.Fatalf("secret row leaked old value: %+v", row)
					}
				}
			}
		}
	}
	if secretRows == 0 {
		t.Fatal("expected secret diff rows")
	}
}

func TestPlanSelectionHonored(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"mcp"}, false)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, target := range plan.Targets {
		if target.Blocked {
			t.Fatalf("target %s blocked: %+v", target.Tool, target.Refusals)
		}
		for _, file := range target.Files {
			for _, row := range file.Rows {
				if strings.Contains(row.Label, "网关地址") || strings.Contains(row.Label, "默认模型") || strings.Contains(row.Label, "模型目录") {
					t.Fatalf("MCP-only plan touched model settings: %s %+v", target.Tool, row)
				}
			}
		}
	}
	result := Apply(cfg, plan, ApplyOptions{})
	if got := targetStatus(result, "claude"); got != "written" {
		t.Fatalf("claude status = %q result=%+v", got, result)
	}
	codexText := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if strings.Contains(codexText, testServer.URL+"/v1") {
		t.Fatal("MCP-only apply rewrote the Codex provider")
	}
	if !strings.Contains(codexText, testServer.URL+"/mcp/magpie/web-search") {
		t.Fatal("MCP-only apply did not update Codex MCP entries")
	}
	claudeSettings := readFile(t, filepath.Join(home, ".claude", "settings.json"))
	if strings.Contains(claudeSettings, testServer.URL) {
		t.Fatal("MCP-only apply rewrote Claude model settings")
	}
	if strings.Contains(claudeSettings, "modelPicker") {
		t.Fatal("MCP-only apply wrote Claude modelPicker")
	}
	claudeConfig := readFile(t, filepath.Join(home, ".claude.json"))
	if !strings.Contains(claudeConfig, testServer.URL+"/mcp/magpie/web-search") {
		t.Fatal("MCP-only apply did not update Claude MCP servers")
	}
}

func TestPlanModelsOnlyLeavesMCPUntouched(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, target := range plan.Targets {
		if target.Blocked {
			t.Fatalf("target %s blocked: %+v", target.Tool, target.Refusals)
		}
		for _, file := range target.Files {
			for _, row := range file.Rows {
				if strings.Contains(row.Label, "MCP") {
					t.Fatalf("models-only plan touched MCP: %s %+v", target.Tool, row)
				}
			}
		}
	}
	result := Apply(cfg, plan, ApplyOptions{})
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if got := targetStatus(result, tool); got != "written" {
			t.Fatalf("%s status = %q result=%+v", tool, got, result)
		}
	}
	codexText := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(codexText, testServer.URL+"/v1") {
		t.Fatal("models-only apply did not update Codex provider")
	}
	if !strings.Contains(codexText, "https://old.example/mcp/magpie/web-search") {
		t.Fatal("models-only apply touched Codex MCP url")
	}
	claudeConfig := readFile(t, filepath.Join(home, ".claude.json"))
	if !strings.Contains(claudeConfig, "https://old.example/mcp/magpie/vision") {
		t.Fatal("models-only apply touched Claude MCP url")
	}
	if !strings.Contains(claudeConfig, "user-mcp") {
		t.Fatal("models-only apply changed unrelated Claude config")
	}
	claudeSettings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireClaudeModelPicker(t, claudeSettings, []claudePickerOptionWant{
		{Model: testDefault, Label: testDefault},
		{Model: "user/current", Label: "user/current"},
	})
}

func TestApplyDefaultModelKeptWhenUnchecked(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	beforeProfile := readFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models"}, false)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	result := Apply(cfg, plan, ApplyOptions{})
	if targetStatus(result, "dsh") != "written" || targetStatus(result, "codex") != "written" || targetStatus(result, "claude") != "written" {
		t.Fatalf("result = %+v", result)
	}
	afterProfile := readFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	if !strings.Contains(afterProfile, "model: deepseek-flash") {
		t.Fatalf("unchecked default model was changed:\nbefore=%s\nafter=%s", beforeProfile, afterProfile)
	}
	codexText := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(codexText, `model = "user/current"`) {
		t.Fatalf("unchecked default model changed Codex model: %s", codexText)
	}
	claudeSettings := readFile(t, filepath.Join(home, ".claude", "settings.json"))
	if strings.Contains(claudeSettings, "ANTHROPIC_MODEL") {
		t.Fatalf("unchecked default model wrote Claude aliases: %s", claudeSettings)
	}
	requireClaudeModelPicker(t, loadJSONFile(t, filepath.Join(home, ".claude", "settings.json")), []claudePickerOptionWant{
		{Model: testDefault, Label: testDefault},
		{Model: "user/current", Label: "user/current"},
	})

	// With the checkbox enabled, all three tools switch defaults.
	cfg2 := syncPlanConfig(t, home)
	input2 := syncInput([]string{"dsh", "codex", "claude"}, []string{"models"}, true)
	input2.Models = syncModels(t)
	plan2, err := Plan(cfg2, input2)
	if err != nil {
		t.Fatalf("Plan second: %v", err)
	}
	result2 := Apply(cfg2, plan2, ApplyOptions{})
	if targetStatus(result2, "dsh") != "written" || targetStatus(result2, "codex") != "written" || targetStatus(result2, "claude") != "written" {
		t.Fatalf("second result = %+v", result2)
	}
	if got := readFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")); !strings.Contains(got, "model: "+testDefault) {
		t.Fatalf("DSH default model not updated: %s", got)
	}
	if got := readFile(t, filepath.Join(home, ".codex", "config.toml")); !strings.Contains(got, fmt.Sprintf("model = %q", testDefault)) {
		t.Fatalf("Codex default model not updated: %s", got)
	}
	if got := readFile(t, filepath.Join(home, ".claude", "settings.json")); !strings.Contains(got, "ANTHROPIC_MODEL") {
		t.Fatalf("Claude aliases not updated: %s", got)
	}
	requireClaudeModelPicker(t, loadJSONFile(t, filepath.Join(home, ".claude", "settings.json")), []claudePickerOptionWant{
		{Model: testDefault, Label: testDefault},
		{Model: "user/current", Label: "user/current"},
	})
}

func TestApplySecondRunIsUnchanged(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	first, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if result := Apply(cfg, first, ApplyOptions{}); targetStatus(result, "dsh") != "written" || targetStatus(result, "codex") != "written" || targetStatus(result, "claude") != "written" {
		t.Fatalf("first apply = %+v", result)
	}
	before := takeSnapshot(t, home)
	second, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan second: %v", err)
	}
	for _, target := range second.Targets {
		if target.Blocked || target.ChangedFiles != 0 {
			t.Fatalf("second plan %s blocked=%v changed=%d files=%+v", target.Tool, target.Blocked, target.ChangedFiles, target.Files)
		}
	}
	result := Apply(cfg, second, ApplyOptions{})
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if got := targetStatus(result, tool); got != "unchanged" {
			t.Fatalf("second apply %s status = %q result=%+v", tool, got, result)
		}
	}
	after := takeSnapshot(t, home)
	if !snapshotsEqual(before, after) {
		t.Fatal("unchanged apply modified files or mtimes")
	}
}

func stringMustRead(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func targetStatus(result ApplyResult, tool string) string {
	for _, target := range result.Targets {
		if target.Tool == tool {
			return target.Status
		}
	}
	return ""
}

func TestApplyClaudeSkippedWithoutConsent(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	beforeSettings := readFile(t, filepath.Join(home, ".claude", "settings.json"))
	beforeConfig := readFile(t, filepath.Join(home, ".claude.json"))
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	result := Apply(cfg, plan, ApplyOptions{SkipClaude: true})
	if got := targetStatus(result, "claude"); got != "skipped" {
		t.Fatalf("claude status = %q result=%+v", got, result)
	}
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex status = %q result=%+v", got, result)
	}
	if got := readFile(t, filepath.Join(home, ".claude", "settings.json")); got != beforeSettings {
		t.Fatal("Claude settings changed without consent")
	}
	if got := readFile(t, filepath.Join(home, ".claude.json")); got != beforeConfig {
		t.Fatal("Claude user config changed without consent")
	}
}

func TestApplyRenameFailureRestoresToolAndContinues(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	cfg.FileRename = func(oldName, newName string) error {
		if strings.Contains(filepath.ToSlash(newName), ".dsh/profiles/") {
			return fmt.Errorf("injected rename failure for %s", newName)
		}
		return os.Rename(oldName, newName)
	}
	result := Apply(cfg, plan, ApplyOptions{})
	if got := targetStatus(result, "dsh"); got != "recovered" {
		t.Fatalf("dsh status = %q result=%+v", got, result)
	}
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex status = %q result=%+v", got, result)
	}
	if got := targetStatus(result, "claude"); got != "written" {
		t.Fatalf("claude status = %q result=%+v", got, result)
	}
	if got := readFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml")); got != stringMustRead(t, filepath.Join(testFixtures, "home", ".dsh", "cordis.patch.yml")) {
		t.Fatal("DSH global patch was not restored after rename failure")
	}
	if got := readFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")); got != stringMustRead(t, filepath.Join(testFixtures, "home", ".dsh", "profiles", "multica", "cordis.patch.yml")) {
		t.Fatal("DSH profile patch was not restored after rename failure")
	}
	if !strings.Contains(readFile(t, filepath.Join(home, ".codex", "config.toml")), testServer.URL+"/v1") {
		t.Fatal("Codex was not written after DSH failure")
	}
}

func TestApplyReadbackMismatchRestoresToolAndContinues(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	beforeSettings := readFile(t, filepath.Join(home, ".claude", "settings.json"))
	beforeConfig := readFile(t, filepath.Join(home, ".claude.json"))
	input := syncInput([]string{"codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	corrupted := false
	cfg.FileRename = func(oldName, newName string) error {
		if err := os.Rename(oldName, newName); err != nil {
			return err
		}
		if !corrupted && filepath.Base(newName) == "settings.json" {
			corrupted = true
			return os.WriteFile(newName, []byte(`{"corrupt":"readback"}`), 0o600)
		}
		return nil
	}
	result := Apply(cfg, plan, ApplyOptions{})
	if got := targetStatus(result, "claude"); got != "recovered" {
		t.Fatalf("claude status = %q result=%+v", got, result)
	}
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex status = %q result=%+v", got, result)
	}
	if got := readFile(t, filepath.Join(home, ".claude", "settings.json")); got != beforeSettings {
		t.Fatal("Claude settings not restored after readback mismatch")
	}
	if got := readFile(t, filepath.Join(home, ".claude.json")); got != beforeConfig {
		t.Fatal("Claude user config not restored after readback mismatch")
	}
}

func TestApplyRestoreFailureReportsPathsAndContinues(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	globalRenames := 0
	cfg.FileRename = func(oldName, newName string) error {
		if filepath.Clean(newName) == filepath.Clean(globalPath) {
			globalRenames++
			if globalRenames == 1 {
				return os.Rename(oldName, newName)
			}
			return fmt.Errorf("injected restore failure")
		}
		if strings.Contains(filepath.ToSlash(newName), ".dsh/profiles/") {
			return fmt.Errorf("injected profile rename failure")
		}
		return os.Rename(oldName, newName)
	}
	result := Apply(cfg, plan, ApplyOptions{})
	var dsh ApplyTargetResult
	for _, target := range result.Targets {
		if target.Tool == "dsh" {
			dsh = target
		}
	}
	if dsh.Status != "restore_failed" {
		t.Fatalf("dsh status = %q result=%+v", dsh.Status, result)
	}
	if len(dsh.RestoreFailedFiles) == 0 || !strings.Contains(strings.Join(dsh.RestoreFailedFiles, ","), globalPath) {
		t.Fatalf("restore failed files = %v", dsh.RestoreFailedFiles)
	}
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex status = %q result=%+v", got, result)
	}
}

func TestPlanRefusalClasses(t *testing.T) {
	t.Run("parse", func(t *testing.T) {
		home := setupTest(t)
		if err := os.WriteFile(filepath.Join(home, ".codex", "config.toml"), []byte("model = [\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models"}, true)
		input.Models = syncModels(t)
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatal(err)
		}
		codex := planTarget(plan, "codex")
		if !codex.Blocked || codex.BlockedClass != string(RefusalParse) {
			t.Fatalf("codex = %+v", codex)
		}
		for _, tool := range []string{"dsh", "claude"} {
			if planTarget(plan, tool).Blocked {
				t.Fatalf("%s should not be blocked by Codex parse failure", tool)
			}
		}
	})
	t.Run("unsafe edit", func(t *testing.T) {
		home := setupTest(t)
		if err := os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"env":"bad"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"claude"}, []string{"models"}, true)
		input.Models = syncModels(t)
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatal(err)
		}
		claude := planTarget(plan, "claude")
		if !claude.Blocked || claude.BlockedClass != string(RefusalUnsafeEdit) {
			t.Fatalf("claude = %+v", claude)
		}
	})
	t.Run("path", func(t *testing.T) {
		home := setupTest(t)
		outside := filepath.Join(filepath.Dir(home), "outside.json")
		if err := os.WriteFile(outside, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
		userConfig := filepath.Join(home, ".claude.json")
		if err := os.Remove(userConfig); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, userConfig); err != nil {
			t.Fatal(err)
		}
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"claude"}, []string{"mcp"}, false)
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatal(err)
		}
		claude := planTarget(plan, "claude")
		if !claude.Blocked || claude.BlockedClass != string(RefusalPath) {
			t.Fatalf("claude = %+v", claude)
		}
	})
	t.Run("unwritable", func(t *testing.T) {
		home := setupTest(t)
		codexDir := filepath.Join(home, ".codex")
		if err := os.Chmod(codexDir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(codexDir, 0o755) })
		cfg := syncPlanConfig(t, home)
		cfg.CodexHome = codexDir
		input := syncInput([]string{"codex"}, []string{"models"}, true)
		input.Models = syncModels(t)
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatal(err)
		}
		codex := planTarget(plan, "codex")
		if !codex.Blocked || codex.BlockedClass != string(RefusalUnwritable) {
			t.Fatalf("codex = %+v", codex)
		}
	})
	t.Run("credential conflict", func(t *testing.T) {
		home := setupTest(t)
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		text := readFile(t, profilePath)
		text = strings.Replace(text, "        apiKeyEnv: OLD_MAGPIE_KEY\n", "        apiKeyEnv: OLD_MAGPIE_KEY\n        apiKey: retained-secret\n", 1)
		if err := os.WriteFile(profilePath, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"dsh"}, []string{"models"}, true)
		input.Models = syncModels(t)
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatal(err)
		}
		dsh := planTarget(plan, "dsh")
		if !dsh.Blocked || dsh.BlockedClass != string(RefusalCredentialConflict) {
			t.Fatalf("dsh = %+v", dsh)
		}
	})
}

func planTarget(plan *SyncPlan, tool string) TargetPlan {
	for _, target := range plan.Targets {
		if target.Tool == tool {
			return target
		}
	}
	return TargetPlan{}
}

func TestNewProcessKeyStatus(t *testing.T) {
	base := Config{APIKey: "synthetic-effective-key"}
	cases := []struct {
		name string
		env  []string
		want string
	}{
		{"available", []string{"MAGPIE_API_KEY=synthetic-effective-key"}, "available"},
		{"missing", []string{"HOME=/tmp"}, "missing"},
		{"mismatch", []string{"MAGPIE_API_KEY=another-synthetic-key"}, "mismatch"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			cfg.Env = tc.env
			if got := NewProcessKeyStatus(cfg); got != tc.want {
				t.Fatalf("status = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestApplyRenameFailureBeforeReplaceReportsUnwritten(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	cfg.FileRename = func(oldName, newName string) error {
		if strings.Contains(filepath.ToSlash(newName), ".dsh/") {
			return fmt.Errorf("injected rename failure")
		}
		return os.Rename(oldName, newName)
	}
	result := Apply(cfg, plan, ApplyOptions{})
	if got := targetStatus(result, "dsh"); got != "unwritten" {
		t.Fatalf("dsh status = %q result=%+v", got, result)
	}
	if got := readFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml")); got != stringMustRead(t, filepath.Join(testFixtures, "home", ".dsh", "cordis.patch.yml")) {
		t.Fatal("DSH global patch changed despite unwritten result")
	}
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex status = %q result=%+v", got, result)
	}
}

func TestPlanFingerprintTracksRefusedFileContent(t *testing.T) {
	home := setupTest(t)
	codexConfig := filepath.Join(home, ".codex", "config.toml")
	if err := os.WriteFile(codexConfig, []byte("model = [\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"codex"}, []string{"models"}, true)
	input.Models = syncModels(t)
	first, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan first: %v", err)
	}
	codex := planTarget(first, "codex")
	if !codex.Blocked || codex.BlockedClass != string(RefusalParse) {
		t.Fatalf("codex = %+v", codex)
	}
	if err := os.WriteFile(codexConfig, []byte("model = [changed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan second: %v", err)
	}
	if first.FileFingerprint() == second.FileFingerprint() {
		t.Fatal("refused file content change did not change file fingerprint")
	}
}

func TestPlanDiffRowsLabelsGatewayAndSecrets(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	foundGateway := false
	foundSecret := false
	for _, target := range plan.Targets {
		for _, file := range target.Files {
			seenRows := make(map[string]bool)
			seenKeys := make(map[string]bool)
			for _, row := range file.Rows {
				if row.Key == "" {
					t.Fatalf("%s has row without a stable key: %+v", file.Path, row)
				}
				if seenKeys[row.Key] {
					t.Fatalf("%s has duplicate row key %q", file.Path, row.Key)
				}
				seenKeys[row.Key] = true
				rowKey := fmt.Sprintf("%s|%s|%s|%s|%t|%s", row.Kind, row.Label, row.Old, row.New, row.Secret, row.EnvRef)
				if seenRows[rowKey] {
					t.Fatalf("%s has duplicate row %+v rows=%+v", file.Path, row, file.Rows)
				}
				seenRows[rowKey] = true
				if strings.Contains(row.Label, "网关地址") {
					if row.Old == "https://old.example" && row.New != "" {
						foundGateway = true
					}
				} else if row.Old != "" || row.New != "" {
					t.Fatalf("non-gateway row carried values: %+v", row)
				}
				if row.Secret {
					foundSecret = true
					if row.Old != "" || row.New != "" {
						t.Fatalf("secret row leaked values: %+v", row)
					}
					if row.EnvRef != "" && row.EnvRef != APIKeyEnv {
						t.Fatalf("secret row env ref = %+v", row)
					}
				}
			}
		}
	}
	if !foundGateway {
		t.Fatal("preview rows did not show gateway address old/new")
	}
	if !foundSecret {
		t.Fatal("preview rows did not mark secrets")
	}
}

func TestPlanDiffRowsIdentifyClaudeModelPickerOptions(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"claude"}, []string{"models"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	var settingsFile *FilePlan
	for targetIndex := range plan.Targets {
		for fileIndex := range plan.Targets[targetIndex].Files {
			file := &plan.Targets[targetIndex].Files[fileIndex]
			if file.Path == settingsPath {
				settingsFile = file
			}
		}
	}
	if settingsFile == nil {
		t.Fatalf("Claude settings file missing from plan: %+v", plan.Targets)
	}
	rowsByKey := make(map[string]DiffRow, len(settingsFile.Rows))
	for _, row := range settingsFile.Rows {
		if row.Key == "" {
			t.Fatalf("row has empty stable key: %+v", row)
		}
		if _, exists := rowsByKey[row.Key]; exists {
			t.Fatalf("duplicate stable row key %q", row.Key)
		}
		rowsByKey[row.Key] = row
	}
	for index, model := range input.Models {
		prefix := fmt.Sprintf("options[%d:%s]", index, model.ID)
		for _, field := range []string{"description", "label", "model"} {
			key := fmt.Sprintf("modelPicker.options[%d].%s", index, field)
			row, exists := rowsByKey[key]
			if !exists {
				t.Fatalf("missing modelPicker row key %q in %+v", key, settingsFile.Rows)
			}
			if !strings.HasPrefix(row.Label, prefix+" · ") {
				t.Fatalf("row %q label = %q, want prefix %q", key, row.Label, prefix)
			}
		}
	}
	second, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan second: %v", err)
	}
	for targetIndex := range second.Targets {
		for fileIndex := range second.Targets[targetIndex].Files {
			file := &second.Targets[targetIndex].Files[fileIndex]
			if file.Path != settingsPath {
				continue
			}
			if len(file.Rows) != len(settingsFile.Rows) {
				t.Fatalf("second plan row count = %d, want %d", len(file.Rows), len(settingsFile.Rows))
			}
			for rowIndex := range file.Rows {
				if file.Rows[rowIndex].Key != settingsFile.Rows[rowIndex].Key || file.Rows[rowIndex].Label != settingsFile.Rows[rowIndex].Label {
					t.Fatalf("row %d changed between plans: first=%+v second=%+v", rowIndex, settingsFile.Rows[rowIndex], file.Rows[rowIndex])
				}
			}
		}
	}
}

func TestPlanUnchangedFilesSkipWritePreflight(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if result := Apply(cfg, plan, ApplyOptions{}); result.Targets == nil {
		t.Fatal("Apply returned no targets")
	}
	dirs := []string{
		filepath.Join(home, ".dsh"),
		filepath.Join(home, ".codex"),
		filepath.Join(home, ".claude"),
	}
	for _, dir := range dirs {
		if err := os.Chmod(dir, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	}
	second, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan second: %v", err)
	}
	for _, tool := range []string{"dsh", "codex", "claude"} {
		target := planTarget(second, tool)
		if target.Blocked || len(target.Refusals) != 0 {
			t.Fatalf("%s unchanged files were refused in read-only dir: %+v", tool, target)
		}
		if target.ChangedFiles != 0 {
			t.Fatalf("%s changed files = %d, want 0", tool, target.ChangedFiles)
		}
	}
}

func TestComputeDiffRowsReportsUnlistedRows(t *testing.T) {
	cfg := syncPlanConfig(t, setupTest(t))
	entries := make(map[string]string, 100)
	for i := 0; i < 100; i++ {
		entries[fmt.Sprintf("key%03d", i)] = fmt.Sprintf("value-%d", i)
	}
	payload, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	rows, added, updated, removed, retained, unlisted := computeDiffRows(cfg, "claude", "/home/test/.claude/settings.json", "{}", string(payload))
	if len(rows) != diffRowLimit {
		t.Fatalf("rows = %d, want %d", len(rows), diffRowLimit)
	}
	if added != 100 || updated != 0 || removed != 0 || retained != 0 {
		t.Fatalf("counts = added:%d updated:%d removed:%d retained:%d", added, updated, removed, retained)
	}
	if unlisted != 20 {
		t.Fatalf("unlisted = %d, want 20", unlisted)
	}
}
