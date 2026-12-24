package render

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeSyncTestCodex(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

const syncTestCodexCatalogScript = "#!/bin/sh\ncat <<'JSON'\n{\"models\":[{\"slug\":\"user/current\",\"display_name\":\"User Current\"}]}\nJSON\n"

func TestPlanListsMissingCodexCatalogAsGeneratedOnWrite(t *testing.T) {
	home := setupTest(t)
	catalogPath := filepath.Join(home, ".codex", "models.json")
	if err := os.Remove(catalogPath); err != nil {
		t.Fatal(err)
	}
	cfg := syncPlanConfig(t, home)
	marker := filepath.Join(t.TempDir(), "codex-ran")
	cfg.CodexPath = writeSyncTestCodex(t, "#!/bin/sh\necho ran > "+marker+"\n"+strings.TrimPrefix(syncTestCodexCatalogScript, "#!/bin/sh\n"))
	before := takeSnapshot(t, home)
	input := syncInput([]string{"codex"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)

	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("Plan executed codex: %v", err)
	}
	if _, err := os.Stat(catalogPath); !os.IsNotExist(err) {
		t.Fatalf("Plan created catalog: %v", err)
	}
	if got := takeSnapshot(t, home); !snapshotsEqual(before, got) {
		t.Fatal("Plan changed HOME while listing deferred catalog")
	}
	codex := planTarget(plan, "codex")
	if codex.Blocked {
		t.Fatalf("codex unexpectedly blocked: %+v", codex)
	}
	var catalogRow *FilePlan
	for index := range codex.Files {
		if codex.Files[index].Path == catalogPath {
			catalogRow = &codex.Files[index]
		}
	}
	if catalogRow == nil {
		t.Fatalf("plan missing deferred catalog row: %+v", codex.Files)
	}
	if !catalogRow.Changed || catalogRow.Existed || !catalogRow.GenerateOnWrite || catalogRow.Note != "写入时生成" {
		t.Fatalf("catalog row = %+v", *catalogRow)
	}
	if len(catalogRow.Rows) != 0 {
		t.Fatalf("deferred catalog row exposed rows: %+v", catalogRow.Rows)
	}

	result := Apply(cfg, plan, ApplyOptions{})
	if got := targetStatus(result, "codex"); got != "written" {
		t.Fatalf("codex status = %q result=%+v", got, result)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("Apply did not generate catalog through codex: %v", err)
	}
	info, err := os.Stat(catalogPath)
	if err != nil {
		t.Fatalf("catalog not written: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("catalog mode = %v", info.Mode().Perm())
	}
	catalog := readFile(t, catalogPath)
	if !strings.Contains(catalog, `"slug":"`+testDefault+`"`) || !strings.Contains(catalog, `"slug":"user/current"`) {
		t.Fatalf("catalog content = %s", catalog)
	}
	config := readFile(t, filepath.Join(home, ".codex", "config.toml"))
	if !strings.Contains(config, "model_catalog_json = \""+catalogPath+"\"") {
		t.Fatalf("config missing catalog reference:\n%s", config)
	}

	startupHome := t.TempDir()
	for _, rel := range []string{".dsh", ".codex", ".claude"} {
		if err := os.MkdirAll(filepath.Join(startupHome, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = fmt.Fprintf(w, `{"data":[{"id":%q},{"id":"user/current"}]}`, testDefault)
	}))
	defer gateway.Close()
	startupCfg := syncPlanConfig(t, startupHome)
	startupCfg.BaseURL = gateway.URL
	startupCfg.CodexPath = cfg.CodexPath
	startupCfg.Env = buildTestEnv(map[string]string{"HOME": startupHome, "MAGPIE_API_KEY": testKey})
	startup := RunDetailed(startupCfg)
	if len(startup.Warnings) != 0 {
		t.Fatalf("startup warnings = %v", startup.Warnings)
	}
	if got := strings.ReplaceAll(readFile(t, catalogPath), home, "<HOME>"); got != strings.ReplaceAll(readFile(t, filepath.Join(startupHome, ".codex", "models.json")), startupHome, "<HOME>") {
		t.Fatalf("apply catalog differs from startup:\n%s", got)
	}
}

func TestApplyCodexCatalogGenerationFailureLeavesNoPartialState(t *testing.T) {
	cases := []struct {
		name   string
		script string
	}{
		{name: "command fails", script: "#!/bin/sh\necho 'synthetic codex failure' >&2\nexit 1\n"},
		{name: "invalid json", script: "#!/bin/sh\necho 'not-json'\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTest(t)
			codexDir := filepath.Join(home, ".codex")
			if err := os.Remove(filepath.Join(codexDir, "models.json")); err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(codexDir, "config.toml")
			beforeConfig := readFile(t, configPath)
			cfg := syncPlanConfig(t, home)
			cfg.CodexPath = writeSyncTestCodex(t, tc.script)
			input := syncInput([]string{"dsh", "codex"}, []string{"models", "mcp"}, true)
			input.Models = syncModels(t)
			plan, err := Plan(cfg, input)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			for _, target := range plan.Targets {
				if target.Blocked {
					t.Fatalf("target %s blocked: %+v", target.Tool, target.Refusals)
				}
			}

			result := Apply(cfg, plan, ApplyOptions{})
			if got := targetStatus(result, "dsh"); got != "written" {
				t.Fatalf("dsh status = %q result=%+v", got, result)
			}
			var codex ApplyTargetResult
			for _, target := range result.Targets {
				if target.Tool == "codex" {
					codex = target
				}
			}
			if codex.Status != "unwritten" {
				t.Fatalf("codex status = %q result=%+v", codex.Status, codex)
			}
			if !strings.Contains(codex.Reason, "cannot update the Codex model catalog") {
				t.Fatalf("codex reason = %q", codex.Reason)
			}
			if len(codex.Files) == 0 || codex.Files[0] != filepath.Join(codexDir, "models.json") {
				t.Fatalf("codex files = %v", codex.Files)
			}
			if _, err := os.Stat(filepath.Join(codexDir, "models.json")); !os.IsNotExist(err) {
				t.Fatalf("failed generation left catalog behind: %v", err)
			}
			if got := readFile(t, configPath); got != beforeConfig {
				t.Fatalf("failed generation changed config:\n%s", got)
			}
			entries, err := os.ReadDir(codexDir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if entry.Name() != "config.toml" {
					t.Fatalf("failed generation left extra Codex entry %q", entry.Name())
				}
			}
		})
	}
}
