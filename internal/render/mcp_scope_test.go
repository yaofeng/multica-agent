package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func dynamicMCPInput(targets []string, servers []MCPServer) PlanInput {
	return PlanInput{
		Targets:    targets,
		Contents:   []string{"mcp"},
		MCPServers: servers,
	}
}

func TestDynamicMCPSelectionWritesOnlySelectedAndPreservesOthers(t *testing.T) {
	home := t.TempDir()
	cfg := syncPlanConfig(t, home)
	servers := []MCPServer{
		{Name: "magpie-web-search", Path: "/mcp/magpie/web-search", Title: "网页搜索", Group: "builtin"},
		{Name: "magpie-memory", Path: "/mcp/magpie/memory", Title: "记忆", Group: "builtin"},
	}
	plan, err := Plan(cfg, dynamicMCPInput([]string{"dsh", "codex", "claude"}, servers))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	for _, target := range plan.Targets {
		if target.Blocked {
			t.Fatalf("%s blocked: %+v", target.Tool, target.Refusals)
		}
	}
	res := Apply(cfg, plan, ApplyOptions{})
	for _, target := range res.Targets {
		if target.Status != "written" {
			t.Fatalf("%s status = %q reason=%s", target.Tool, target.Status, target.Reason)
		}
	}
	codex := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(codex, "mcp_servers.magpie-memory") || !strings.Contains(codex, "mcp_servers.magpie-web-search") {
		t.Fatalf("codex missing selected servers:\n%s", codex)
	}
	if strings.Contains(codex, "magpie-vision") || strings.Contains(codex, "magpie-hub") {
		t.Fatalf("codex contains unselected fixed servers:\n%s", codex)
	}
	claude := readFile(t, filepath.Join(home, ".claude.json"))
	if !strings.Contains(claude, `"magpie-memory"`) || strings.Contains(claude, `"magpie-vision"`) {
		t.Fatalf("claude dynamic selection mismatch:\n%s", claude)
	}
	dsh := readFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
	if !strings.Contains(dsh, "serverName: magpie-memory") || strings.Contains(dsh, "serverName: magpie-vision") {
		t.Fatalf("dsh dynamic selection mismatch:\n%s", dsh)
	}
}

func TestDynamicMCPCleanupRequiresOwnershipAndKeepsModifiedEntries(t *testing.T) {
	home := t.TempDir()
	cfg := syncPlanConfig(t, home)
	initial := []MCPServer{
		{Name: "magpie-web-search", Path: "/mcp/magpie/web-search"},
		{Name: "magpie-memory", Path: "/mcp/magpie/memory"},
	}
	plan, err := Plan(cfg, dynamicMCPInput([]string{"dsh", "codex", "claude"}, initial))
	if err != nil {
		t.Fatal(err)
	}
	if res := Apply(cfg, plan, ApplyOptions{}); res.Targets[0].Status != "written" {
		t.Fatalf("initial apply: %+v", res)
	}
	manifest := plan.OwnedMCPEntries()
	if len(manifest) == 0 {
		t.Fatal("plan returned no owned MCP manifest entries")
	}

	// Remove memory from selection: candidate cleanup is discovered and default retained.
	next := dynamicMCPInput([]string{"dsh", "codex", "claude"}, initial[:1])
	next.MCPPreviousServers = initial
	next.MCPManifest = manifest
	plan2, err := Plan(cfg, next)
	if err != nil {
		t.Fatal(err)
	}
	candidates := plan2.CleanupCandidates()
	if len(candidates) == 0 {
		t.Fatal("expected cleanup candidates for de-selected memory entries")
	}
	for _, c := range candidates {
		if c.Service == "magpie-memory" && !c.Deletable {
			t.Fatalf("unchanged owned candidate not deletable: %+v", c)
		}
	}
	// Nothing deleted by default.
	if res := Apply(cfg, plan2, ApplyOptions{}); res.Targets[0].Status != "unchanged" && res.Targets[0].Status != "written" {
		t.Fatalf("retain apply: %+v", res)
	}
	codexAfterRetain := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(codexAfterRetain, "mcp_servers.magpie-memory") {
		t.Fatalf("memory deleted without selecting cleanup:\n%s", codexAfterRetain)
	}

	// Select all candidate IDs for deletion.
	next.MCPCleanup = []string{}
	for _, c := range candidates {
		if c.Service == "magpie-memory" {
			next.MCPCleanup = append(next.MCPCleanup, c.ID)
		}
	}
	next.MCPPreviousServers = initial
	next.MCPManifest = plan2.OwnedMCPEntries()
	plan3, err := Plan(cfg, next)
	if err != nil {
		t.Fatal(err)
	}
	res3 := Apply(cfg, plan3, ApplyOptions{})
	for _, target := range res3.Targets {
		if target.Status != "written" {
			t.Fatalf("cleanup apply %s: %+v", target.Tool, target)
		}
	}
	codexAfter := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if strings.Contains(codexAfter, "mcp_servers.magpie-memory") {
		t.Fatalf("memory not removed from codex:\n%s", codexAfter)
	}
	dshAfter := readFile(t, filepath.Join(home, ".dsh", "cordis.patch.yml"))
	if strings.Contains(dshAfter, "serverName: magpie-memory") {
		t.Fatalf("memory not removed from dsh:\n%s", dshAfter)
	}
	claudeAfter := readFile(t, filepath.Join(home, ".claude.json"))
	if strings.Contains(claudeAfter, `"magpie-memory"`) {
		t.Fatalf("memory not removed from claude:\n%s", claudeAfter)
	}

	// Modified owned entry must be retained with a reason, even if selected.
	modifyPath := filepath.Join(home, ".codex", "config.toml")
	raw := readFile(t, modifyPath)
	raw = strings.Replace(raw, "url = \"http://", "url = \"http://modified", 1)
	if err := os.WriteFile(modifyPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	next2 := dynamicMCPInput([]string{"codex"}, nil)
	next2.MCPPreviousServers = initial[:1]
	next2.MCPManifest = plan3.OwnedMCPEntries()
	plan4, err := Plan(cfg, next2)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range plan4.CleanupCandidates() {
		if c.Service == "magpie-web-search" {
			if c.Deletable {
				t.Fatalf("modified entry marked deletable: %+v", c)
			}
			if c.Reason == "" {
				t.Fatalf("modified entry missing reason: %+v", c)
			}
			next2.MCPCleanup = append(next2.MCPCleanup, c.ID)
		}
	}
	plan5, err := Plan(cfg, next2)
	if err != nil {
		t.Fatal(err)
	}
	Apply(cfg, plan5, ApplyOptions{})
	if got := readFile(t, modifyPath); !strings.Contains(got, "magpie-web-search") {
		t.Fatalf("modified user entry deleted:\n%s", got)
	}
}

func TestDynamicMCPDoesNotOverwriteSameNameUserEntry(t *testing.T) {
	home := t.TempDir()
	for _, rel := range []string{".codex", ".dsh", ".claude"} {
		if err := os.MkdirAll(filepath.Join(home, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	codexPath := filepath.Join(home, ".codex", "config.toml")
	userCodex := "[mcp_servers.magpie-memory]\nurl = \"https://user.example/mcp\"\n"
	if err := os.WriteFile(codexPath, []byte(userCodex), 0o600); err != nil {
		t.Fatal(err)
	}
	claudePath := filepath.Join(home, ".claude.json")
	userClaude := `{"mcpServers":{"magpie-memory":{"type":"http","url":"https://user.example/mcp","headers":{"Authorization":"Bearer user-secret"}}}}`
	if err := os.WriteFile(claudePath, []byte(userClaude), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := syncPlanConfig(t, home)
	servers := []MCPServer{{Name: "magpie-memory", Path: "/mcp/magpie/memory"}}
	plan, err := Plan(cfg, dynamicMCPInput([]string{"codex", "claude"}, servers))
	if err != nil {
		t.Fatal(err)
	}
	res := Apply(cfg, plan, ApplyOptions{})
	for _, target := range res.Targets {
		if target.Status == "written" {
			t.Fatalf("same-name user entry overwritten for %s: %+v", target.Tool, target)
		}
	}
	if got := readFile(t, codexPath); !strings.Contains(got, "https://user.example/mcp") || strings.Contains(got, "mcp/magpie/memory") {
		t.Fatalf("codex user entry overwritten:\n%s", got)
	}
	claudeGot := readFile(t, claudePath)
	if !strings.Contains(claudeGot, "Bearer user-secret") || strings.Contains(claudeGot, "mcp/magpie/memory") {
		t.Fatalf("claude user entry overwritten:\n%s", claudeGot)
	}
}

func TestLegacyPlanStillWritesFixedFour(t *testing.T) {
	home := t.TempDir()
	cfg := syncPlanConfig(t, home)
	plan, err := Plan(cfg, PlanInput{Targets: []string{"codex"}, Contents: []string{"mcp"}})
	if err != nil {
		t.Fatal(err)
	}
	Apply(cfg, plan, ApplyOptions{})
	codex := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	for _, name := range []string{"magpie-web-search", "magpie-image-gen", "magpie-vision", "magpie-hub"} {
		if !strings.Contains(codex, "mcp_servers."+name) {
			t.Fatalf("legacy fixed server %s missing:\n%s", name, codex)
		}
	}
}

func TestDynamicMCPZeroSelectedClaudeDoesNotCreateConfig(t *testing.T) {
	home := t.TempDir()
	cfg := syncPlanConfig(t, home)
	claudePath := filepath.Join(home, ".claude.json")
	plan, err := Plan(cfg, dynamicMCPInput([]string{"claude"}, []MCPServer{}))
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	res := Apply(cfg, plan, ApplyOptions{})
	if _, err := os.Stat(claudePath); !os.IsNotExist(err) {
		t.Fatalf("zero-service dynamic MCP created empty .claude.json: %v (result=%+v)", err, res)
	}

	existing := []byte(`{"theme":"dark"}` + "\n")
	if err := os.WriteFile(claudePath, existing, 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err = Plan(cfg, dynamicMCPInput([]string{"claude"}, []MCPServer{}))
	if err != nil {
		t.Fatalf("Plan existing: %v", err)
	}
	res = Apply(cfg, plan, ApplyOptions{})
	if got := readFile(t, claudePath); got != string(existing) {
		t.Fatalf("zero-service dynamic MCP rewrote existing .claude.json without selected or cleanup entries: %q (result=%+v)", got, res)
	}
}
