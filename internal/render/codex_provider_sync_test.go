package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func planWarningsContain(plan *SyncPlan, parts ...string) bool {
	for _, warning := range plan.Warnings {
		matched := true
		for _, part := range parts {
			if !strings.Contains(warning, part) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func codexTarget(t *testing.T, plan *SyncPlan) TargetPlan {
	t.Helper()
	target := planTarget(plan, "codex")
	if target.Tool == "" {
		t.Fatalf("plan has no codex target: %+v", plan.Targets)
	}
	return target
}

func TestSyncModelsOnlyAutoSelectsCodexProviderWithoutChangingModel(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"codex"}, []string{"models"}, false)
	input.Models = syncModels(t)

	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	target := codexTarget(t, plan)
	if target.Blocked {
		t.Fatalf("codex target blocked: %+v", target.Refusals)
	}
	if !planWarningsContain(plan, "model_providers.magpie", "未选用", "本次同步将自动切换") {
		t.Fatalf("preview warnings = %+v, want defined-but-unused provider hint", plan.Warnings)
	}
	result := Apply(cfg, plan, ApplyOptions{SkipClaude: true})
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex apply status = %q result=%+v", got, result)
	}
	config := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, config, "model", "user/current", "unchecked default model must keep the existing Codex model")
	requireString(t, config, "model_provider", "magpie", "Codex provider must switch automatically")
	requireNumber(t, config, "model_context_window", 4096, "unchecked default model must keep context window")
	requireString(t, config, "model_providers.magpie.base_url", testServer.URL+"/v1", "magpie provider definition updated")
	requireString(t, config, "model_catalog_json", filepath.Join(home, ".codex", "models.json"), "model catalog still synced")
	if !strings.Contains(readFile(t, filepath.Join(home, ".codex", "config.toml")), `model_provider = "magpie"`) {
		t.Fatal("expected top-level model_provider = \"magpie\"")
	}

	unchanged, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan second: %v", err)
	}
	if target := codexTarget(t, unchanged); target.ChangedFiles != 0 {
		t.Fatalf("second plan changed files: %+v", target.Files)
	}
	if planWarningsContain(unchanged, "未选用") {
		t.Fatalf("second plan still warns about unselected provider: %+v", unchanged.Warnings)
	}
}

func TestSyncChangeDefaultStillWritesModelAndProvider(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"codex"}, []string{"models"}, true)
	input.Models = []Model{{ID: testDefault, ContextWindow: intPointer(1048576)}, {ID: "user/current"}}

	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	result := Apply(cfg, plan, ApplyOptions{SkipClaude: true})
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex apply status = %q result=%+v", got, result)
	}
	config := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, config, "model", testDefault, "switching default model still writes model")
	requireString(t, config, "model_provider", "magpie", "switching default model still writes provider")
	requireNumber(t, config, "model_context_window", 1048576, "switching default model still writes context window")
	requireString(t, config, "model_providers.magpie.base_url", testServer.URL+"/v1", "provider definition updated")
}

func TestSyncProviderOnlySelectsCodexProviderWithoutDefaultModelOrCatalog(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	modelPath := filepath.Join(home, ".codex", "models.json")
	beforeCatalog := readFile(t, modelPath)
	input := syncInput([]string{"codex"}, []string{"provider"}, false)
	input.Models = nil

	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	target := codexTarget(t, plan)
	if target.Blocked {
		t.Fatalf("codex target blocked: %+v", target.Refusals)
	}
	if len(target.Files) != 1 || filepath.Base(target.Files[0].Path) != "config.toml" || !target.Files[0].Changed {
		t.Fatalf("provider-only plan files = %+v, want only config.toml", target.Files)
	}
	if !planWarningsContain(plan, "model_providers.magpie", "未选用", "本次同步将自动切换") {
		t.Fatalf("preview warnings = %+v, want defined-but-unused provider hint", plan.Warnings)
	}

	result := Apply(cfg, plan, ApplyOptions{SkipClaude: true})
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex apply status = %q result=%+v", got, result)
	}
	config := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, config, "model", "user/current", "provider-only sync must keep model")
	requireNumber(t, config, "model_context_window", 4096, "provider-only sync must keep context window")
	requireString(t, config, "model_provider", "magpie", "provider-only sync selects the Magpie provider")
	requireString(t, config, "model_providers.magpie.base_url", testServer.URL+"/v1", "provider definition updated")
	requireMissing(t, config, "model_catalog_json", "provider-only sync must not write model catalog setting")
	requireString(t, config, "mcp_servers.magpie-web-search.url", "https://old.example/mcp/magpie/web-search", "provider-only sync must not touch MCP")
	if got := readFile(t, modelPath); got != beforeCatalog {
		t.Fatal("provider-only sync modified models.json")
	}
}

func TestSyncPreviewWarnsWhenProviderDefinedButUnused(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	configPath := filepath.Join(home, ".codex", "config.toml")
	text := strings.Replace(readFile(t, configPath), "model_provider = \"user\"\n", "", 1)
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}

	mcpInput := syncInput([]string{"codex"}, []string{"mcp"}, false)
	mcpPlan, err := Plan(cfg, mcpInput)
	if err != nil {
		t.Fatalf("Plan mcp: %v", err)
	}
	if !planWarningsContain(mcpPlan, "model_providers.magpie", "未选用", "单独选择 Codex provider") {
		t.Fatalf("MCP-only preview warnings = %+v, want unselected provider hint", mcpPlan.Warnings)
	}
	mcpResult := Apply(cfg, mcpPlan, ApplyOptions{SkipClaude: true})
	if got := targetStatus(mcpResult, "codex"); got != "written" {
		t.Fatalf("mcp apply status = %q result=%+v", got, mcpResult)
	}
	config := loadTOMLFile(t, configPath)
	requireMissing(t, config, "model_provider", "MCP-only sync must not switch provider")

	modelsInput := syncInput([]string{"codex"}, []string{"models"}, false)
	modelsPlan, err := Plan(cfg, modelsInput)
	if err != nil {
		t.Fatalf("Plan models: %v", err)
	}
	if !planWarningsContain(modelsPlan, "model_providers.magpie", "未选用", "本次同步将自动切换") {
		t.Fatalf("models preview warnings = %+v, want auto-switch hint", modelsPlan.Warnings)
	}
	if got := targetStatus(Apply(cfg, modelsPlan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
		t.Fatalf("models apply status = %q", got)
	}
	config = loadTOMLFile(t, configPath)
	requireString(t, config, "model_provider", "magpie", "models sync auto-selects provider")

	afterPlan, err := Plan(cfg, syncInput([]string{"codex"}, []string{"mcp"}, false))
	if err != nil {
		t.Fatalf("Plan after: %v", err)
	}
	if planWarningsContain(afterPlan, "未选用") {
		t.Fatalf("selected provider preview still warned: %+v", afterPlan.Warnings)
	}
}

func TestSyncReconcileMCPOnlyRetainsAutoSelectedProvider(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	configPath := filepath.Join(home, ".codex", "config.toml")
	text := strings.Replace(readFile(t, configPath), "model_provider = \"user\"\n", "", 1)
	if err := os.WriteFile(configPath, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	mcpInput := syncInput([]string{"codex"}, []string{"mcp"}, false)
	mcpPlan, err := Plan(cfg, mcpInput)
	if err != nil {
		t.Fatalf("Plan mcp: %v", err)
	}
	if got := targetStatus(Apply(cfg, mcpPlan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
		t.Fatalf("mcp apply status = %q", got)
	}
	requireMissing(t, loadTOMLFile(t, configPath), "model_provider", "MCP-only sync must not switch provider")

	modelsInput := syncInput([]string{"codex"}, []string{"models"}, false)
	modelsPlan, err := Plan(cfg, modelsInput)
	if err != nil {
		t.Fatalf("Plan models: %v", err)
	}
	if got := targetStatus(Apply(cfg, modelsPlan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
		t.Fatalf("models apply status = %q", got)
	}
	requireString(t, loadTOMLFile(t, configPath), "model_provider", "magpie", "provider auto-selected")

	reconcilePlan, err := Plan(cfg, mcpInput)
	if err != nil {
		t.Fatalf("Plan reconcile: %v", err)
	}
	if target := codexTarget(t, reconcilePlan); target.ChangedFiles != 0 {
		t.Fatalf("MCP-only reconcile changed codex files: %+v", target.Files)
	}
	if got := targetStatus(Apply(cfg, reconcilePlan, ApplyOptions{SkipClaude: true}), "codex"); got != "unchanged" {
		t.Fatalf("reconcile apply status = %q", got)
	}
	requireString(t, loadTOMLFile(t, configPath), "model_provider", "magpie", "auto-selected provider retained")
	requireString(t, loadTOMLFile(t, configPath), "model", "user/current", "model retained")
}
