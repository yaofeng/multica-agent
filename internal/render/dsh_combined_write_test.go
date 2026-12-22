package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDSHCombinedCandidateGroupPrechecksAllFiles(t *testing.T) {
	home := setupTest(t)
	multicaProfile := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	multicaBefore := readFile(t, multicaProfile)
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	globalBefore := readFile(t, globalPath)

	readOnlyDir := filepath.Join(home, ".dsh", "profiles", "zzz-mcp")
	if err := os.MkdirAll(readOnlyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	readOnlyPath := filepath.Join(readOnlyDir, "cordis.patch.yml")
	readOnlyText := `- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-hub
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
`
	if err := os.WriteFile(readOnlyPath, []byte(readOnlyText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readOnlyDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(readOnlyDir, 0o755) })

	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("expected combined DSH commit warning, got %q", stderr)
	}
	if got := readFile(t, multicaProfile); got != multicaBefore {
		t.Fatalf("writable multica profile provider update committed despite another DSH file failure:\n%s", got)
	}
	if got := readFile(t, readOnlyPath); got != readOnlyText {
		t.Fatalf("read-only MCP-only profile changed:\n%s", got)
	}
	if got := readFile(t, globalPath); got != globalBefore {
		t.Fatalf("global patch changed despite combined DSH failure:\n%s", got)
	}
	cfg := loadTOMLFile(t, filepath.Join(home, ".codex", "config.toml"))
	requireString(t, cfg, "model_providers.magpie.base_url", testServer.URL+"/v1", "Codex rendered when DSH group failed")
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	requireString(t, settings, "env.ANTHROPIC_BASE_URL", testServer.URL, "Claude rendered when DSH group failed")
}
