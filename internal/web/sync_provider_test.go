package web

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncModelsWithoutDefaultModelAutoSelectsCodexProvider(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"codex"}, []string{"models"}, "", false, nil)
	configText := string(readTestFile(t, filepath.Join(setup.env.cfg.Home, ".codex", "config.toml")))
	if !strings.Contains(configText, `model_provider = "magpie"`) {
		t.Fatalf("models sync without default model did not select Codex provider:\n%s", configText)
	}
	if strings.Contains(configText, "\nmodel = ") || strings.HasPrefix(configText, "model = ") {
		t.Fatalf("models sync without default model wrote a Codex model:\n%s", configText)
	}
	state := mustSyncState(t, setup.srv)
	if state.Sync.ChangeDefault || state.Sync.DefaultModel != "" {
		t.Fatalf("sync state unexpectedly changed default model: %+v", state.Sync)
	}
}

func TestSyncProviderOnlyContentFlowAndPreviewWarning(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/magpie/connection/save", map[string]any{
		"target": g.target, "api_key": syncTestKey,
	})
	if code != http.StatusOK {
		t.Fatalf("save takeover code=%d payload=%v", code, payload)
	}
	syncQueryAndRefresh(t, srv, session, csrf)

	configPath := filepath.Join(env.cfg.Home, ".codex", "config.toml")
	original := strings.Join([]string{
		`model = "user/current"`,
		`model_provider = "user"`,
		``,
		`[model_providers.magpie]`,
		`name = "magpie"`,
		`base_url = "https://old.example/v1"`,
		`wire_api = "responses"`,
		`requires_openai_auth = false`,
		``,
	}, "\n")
	if err := os.WriteFile(configPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	catalogPath := filepath.Join(env.cfg.Home, ".codex", "models.json")
	beforeCatalog := []byte("{\"models\":[]}\n")
	if err := os.WriteFile(catalogPath, beforeCatalog, 0o600); err != nil {
		t.Fatal(err)
	}

	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"codex"}, []string{"provider"}, "", ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	preview := decodeSyncPreview(t, payload)
	if len(preview.Preview.Selection.Contents) != 1 || preview.Preview.Selection.Contents[0] != "provider" {
		t.Fatalf("preview selection = %+v", preview.Preview.Selection)
	}
	foundWarning := false
	for _, warning := range preview.Preview.Warnings {
		if strings.Contains(warning, "model_providers.magpie") && strings.Contains(warning, "未选用") {
			foundWarning = true
		}
	}
	if !foundWarning {
		t.Fatalf("preview warnings = %+v, want defined-but-unused provider hint", preview.Preview.Warnings)
	}
	if preview.ConfirmToken == "" || !preview.Preview.HasChanges {
		t.Fatalf("provider preview returned no confirmable changes: %+v", preview)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": preview.ConfirmToken})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	opID, _ := payload["operation_id"].(string)
	op := waitSyncOperation(t, srv, session, csrf, opID)
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
	configText := string(readTestFile(t, configPath))
	if !strings.Contains(configText, `model_provider = "magpie"`) {
		t.Fatalf("provider-only sync did not select magpie:\n%s", configText)
	}
	if !strings.Contains(configText, `model = "user/current"`) {
		t.Fatalf("provider-only sync changed the model:\n%s", configText)
	}
	if !strings.Contains(configText, `base_url = "`+g.target+`/v1"`) {
		t.Fatalf("provider-only sync did not update provider base URL:\n%s", configText)
	}
	if got := readTestFile(t, catalogPath); string(got) != string(beforeCatalog) {
		t.Fatalf("provider-only sync changed models.json: %s", got)
	}
	view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if view.ConfirmedScope == nil || len(view.ConfirmedScope.Contents) != 1 || view.ConfirmedScope.Contents[0] != "provider" {
		t.Fatalf("confirmed scope = %+v", view.ConfirmedScope)
	}
}
