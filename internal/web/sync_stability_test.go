package web

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/yaofeng/multica-agent/internal/render"
)

func TestSyncModelSnapshotHashIgnoresModelOrder(t *testing.T) {
	displayName := "Model A"
	contextWindow := 128000
	maxTokens := 8192
	models := []render.Model{
		{ID: "zeta", DisplayName: &displayName, ContextWindow: &contextWindow, MaxTokens: &maxTokens, Input: []string{"text", "image"}},
		{ID: "alpha", Input: []string{"text"}},
		{ID: "middle", ContextWindow: &contextWindow},
	}
	reordered := []render.Model{models[2], models[0], models[1]}
	reversed := []render.Model{models[1], models[2], models[0]}

	base := syncModelSnapshotHash(models)
	if base == "" {
		t.Fatal("empty model snapshot hash")
	}
	if got := syncModelSnapshotHash(reordered); got != base {
		t.Fatalf("hash depends on model order: reordered=%s base=%s", got, base)
	}
	if got := syncModelSnapshotHash(reversed); got != base {
		t.Fatalf("hash depends on model order: reversed=%s base=%s", got, base)
	}
}

func writeTestDSHProfile(t *testing.T, home, name, text string) {
	t.Helper()
	directory := filepath.Join(home, ".dsh", "profiles", name)
	if err := os.MkdirAll(directory, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "package.json"), []byte(`{"dsh":{"profile":{"bundles":["@deepseek-ai/dsh-base"]}}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "cordis.patch.yml"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func syncPreviewDSHFileOrder(t *testing.T, response SyncPreviewResponse) []string {
	t.Helper()
	if response.Preview == nil {
		t.Fatalf("preview response missing preview: %+v", response)
	}
	for _, target := range response.Preview.Targets {
		if target.Tool != "dsh" {
			continue
		}
		paths := make([]string, 0, len(target.Files))
		for _, file := range target.Files {
			paths = append(paths, file.Path)
		}
		return paths
	}
	t.Fatalf("preview response missing dsh target: %+v", response.Preview.Targets)
	return nil
}

func TestSyncPreviewRecheckStableWithMultipleDSHProfiles(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	profileText := `# existing profile
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/other-keep
`
	for _, name := range []string{"acp", "dsh-tui", "web"} {
		writeTestDSHProfile(t, env.cfg.Home, name, profileText)
	}

	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)
	before := snapshotSyncHome(t, env.cfg.Home)

	selection := syncBody([]string{"dsh"}, []string{"models"}, "demo/base", "")
	code, payload := syncPreviewCall(t, srv, session, csrf, selection)
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	first := decodeSyncPreview(t, payload)
	if first.ConfirmToken == "" || first.Preview == nil {
		t.Fatalf("first preview = %+v", first)
	}
	wantOrder := syncPreviewDSHFileOrder(t, first)
	wantPaths := make([]string, 0, 5)
	for _, name := range []string{"acp", "dsh-tui", "multica", "web"} {
		wantPaths = append(wantPaths, filepath.Join(env.cfg.Home, ".dsh", "profiles", name, "cordis.patch.yml"))
	}
	// The global patch keeps a fixed position after the sorted profile files.
	wantPaths = append(wantPaths, filepath.Join(env.cfg.Home, ".dsh", "cordis.patch.yml"))
	if len(wantOrder) != len(wantPaths) {
		t.Fatalf("DSH file order = %v, want %v", wantOrder, wantPaths)
	}
	for index := range wantPaths {
		if wantOrder[index] != wantPaths[index] {
			t.Fatalf("DSH file order = %v, want %v", wantOrder, wantPaths)
		}
	}

	token := first.ConfirmToken
	for iteration := 0; iteration < 6; iteration++ {
		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"models"}, "demo/base", ""))
		if code != http.StatusOK {
			t.Fatalf("preview[%d] code=%d payload=%v", iteration, code, payload)
		}
		fresh := decodeSyncPreview(t, payload)
		gotOrder := syncPreviewDSHFileOrder(t, fresh)
		if len(gotOrder) != len(wantOrder) {
			t.Fatalf("preview[%d] file order = %v, want %v", iteration, gotOrder, wantOrder)
		}
		for index := range wantOrder {
			if gotOrder[index] != wantOrder[index] {
				t.Fatalf("preview[%d] file order = %v, want %v", iteration, gotOrder, wantOrder)
			}
		}
		if fresh.ConfirmToken == "" {
			t.Fatalf("preview[%d] missing token", iteration)
		}

		code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh"}, []string{"models"}, "demo/base", token))
		if code != http.StatusOK {
			t.Fatalf("recheck[%d] code=%d payload=%v", iteration, code, payload)
		}
		recheck := decodeSyncPreview(t, payload)
		if !recheck.Unchanged || recheck.Message != "" || recheck.ConfirmToken == "" || recheck.ConfirmToken == token || recheck.Preview == nil {
			t.Fatalf("recheck[%d] = %+v message=%q", iteration, recheck, recheck.Message)
		}
		recheckOrder := syncPreviewDSHFileOrder(t, recheck)
		if len(recheckOrder) != len(wantOrder) {
			t.Fatalf("recheck[%d] file order = %v, want %v", iteration, recheckOrder, wantOrder)
		}
		for index := range wantOrder {
			if recheckOrder[index] != wantOrder[index] {
				t.Fatalf("recheck[%d] file order = %v, want %v", iteration, recheckOrder, wantOrder)
			}
		}
		token = recheck.ConfirmToken
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
}
