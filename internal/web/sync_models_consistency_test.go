package web

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/yaofeng/multica-agent/internal/render"
)

func writeSyncModelsFakeCodex(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\ncat <<'JSON'\n{\"models\":[{\"slug\":\"user/current\",\"display_name\":\"User Current\"}]}\nJSON\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

type syncHomeFile struct {
	content string
	mode    os.FileMode
}

func snapshotSyncToolFiles(t *testing.T, home string) map[string]syncHomeFile {
	t.Helper()
	out := map[string]syncHomeFile{}
	for _, root := range []string{".dsh", ".codex", ".claude", ".claude.json"} {
		path := filepath.Join(home, root)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			out[root] = syncHomeFile{content: string(raw), mode: info.Mode().Perm()}
			continue
		}
		err = filepath.Walk(path, func(current string, entry os.FileInfo, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(home, current)
			if err != nil {
				return err
			}
			raw, err := os.ReadFile(current)
			if err != nil {
				return err
			}
			out[rel] = syncHomeFile{content: string(raw), mode: entry.Mode().Perm()}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func describeSyncToolFileNames(files map[string]syncHomeFile) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func TestSyncPlanUsesRendererModelParsing(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		modelIDs  []string
		modelName string
	}{
		{
			name:      "multimodal",
			body:      `{"data":[{"id":"demo/base","display_name":"基础模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text","image"]}]}`,
			modelIDs:  []string{"demo/base"},
			modelName: "基础模型",
		},
		{
			name:      "camelCase",
			body:      `{"data":[{"id":"demo/base","displayName":"基础模型","contextWindow":32768,"maxOutputTokens":4096,"inputModalities":["text"]}]}`,
			modelIDs:  []string{"demo/base"},
			modelName: "基础模型",
		},
		{
			name:      "nested",
			body:      `{"data":[{"id":"demo/base","name":"嵌套模型","limits":{"context_window":32768,"max_output_tokens":4096},"architecture":{"input_modalities":["text","image"],"context_window":131072},"top_provider":{"context_length":65536,"max_completion_tokens":8192}}]}`,
			modelIDs:  []string{"demo/base"},
			modelName: "嵌套模型",
		},
		{
			name:      "decimal and exponent numbers",
			body:      `{"data":[{"id":"demo/base","display_name":"基础模型","context_window":1.0e5,"max_output_tokens":4.096e3,"input_modalities":["text"]},{"id":"demo/pro","display_name":"专业模型","context_window":3.2e4,"max_output_tokens":8192,"input_modalities":["text","image"]}]}`,
			modelIDs:  []string{"demo/base", "demo/pro"},
			modelName: "基础模型",
		},
		{
			name:      "duplicate IDs",
			body:      `{"data":[{"id":"demo/base","display_name":"基础模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text"]},{"id":"demo/base","display_name":"重复模型","context_window":999,"max_output_tokens":111,"input_modalities":["image"]},{"id":"demo/pro","display_name":"专业模型","context_window":65536,"max_output_tokens":8192,"input_modalities":["text"]}]}`,
			modelIDs:  []string{"demo/base", "demo/pro"},
			modelName: "基础模型",
		},
		{
			name:      "missing ID",
			body:      `{"data":[{"model":"demo/base","display_name":"基础模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text"]},{"slug":"demo/pro","name":"专业模型","context_window":65536,"max_output_tokens":8192,"input_modalities":["text"]}]}`,
			modelIDs:  []string{"demo/base", "demo/pro"},
			modelName: "基础模型",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runSyncModelConsistencyCase(t, tc.body, tc.modelIDs, tc.modelName, "")
		})
	}
	t.Run("default model switch", func(t *testing.T) {
		body := `{"data":[{"id":"demo/base","display_name":"基础模型","context_window":32768,"max_output_tokens":4096,"input_modalities":["text"]},{"id":"demo/pro","display_name":"专业模型","context_window":65536,"max_output_tokens":8192,"input_modalities":["text","image"]}]}`
		runSyncModelConsistencyCase(t, body, []string{"demo/base", "demo/pro"}, "基础模型", "demo/pro")
	})
}

func runSyncModelConsistencyCase(t *testing.T, modelsBody string, wantIDs []string, modelName, defaultModel string) {
	t.Helper()
	fakeCodex := writeSyncModelsFakeCodex(t)
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, modelsBody))
	lookup := func(name string) (string, error) {
		if name == "codex" {
			return fakeCodex, nil
		}
		return "/usr/local/bin/" + name, nil
	}
	srv, env := startSyncTestEnv(t, g, func(env *testEnv) {
		env.cfg.LookPath = lookup
	})
	session, csrf := newBAPISession(t, srv)
	syncQueryAndRefresh(t, srv, session, csrf)

	view := decodeSyncPage(t, apiJSONCallGet(t, srv, session, "/api/sync"))
	if !view.Entry.Ready || view.Entry.Blocked || view.Entry.Failure != nil {
		t.Fatalf("entry = %+v", view.Entry)
	}
	if view.Source.ModelsCount != len(wantIDs) {
		t.Fatalf("models count = %d, want %d", view.Source.ModelsCount, len(wantIDs))
	}
	if len(view.Models) != len(wantIDs) {
		t.Fatalf("model options = %+v, want %v", view.Models, wantIDs)
	}
	for index, id := range wantIDs {
		if view.Models[index].ID != id {
			t.Fatalf("model option %d = %+v, want %s", index, view.Models[index], id)
		}
	}
	if view.Models[0].Name != modelName {
		t.Fatalf("model option name = %q, want %q", view.Models[0].Name, modelName)
	}

	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"dsh", "codex", "claude"}, []string{"models", "mcp"}, defaultModel, ""))
	if code != http.StatusOK {
		t.Fatalf("preview code=%d payload=%v", code, payload)
	}
	response := decodeSyncPreview(t, payload)
	if response.ConfirmToken == "" || response.Preview == nil || response.Preview.Blocked || !response.Preview.HasChanges {
		t.Fatalf("preview = %+v", response)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": response.ConfirmToken, "claude_consent": true})
	if code != http.StatusOK {
		t.Fatalf("apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	if op["status"] != "done" {
		t.Fatalf("operation = %v", op)
	}
	result, _ := op["result"].(map[string]any)
	targets, _ := result["targets"].([]any)
	for _, raw := range targets {
		item, _ := raw.(map[string]any)
		if item["result"] != "written" {
			t.Fatalf("page sync target %v = %v", item["tool"], item["result"])
		}
	}

	startupHome := t.TempDir()
	for _, rel := range []string{".dsh", ".codex", ".claude"} {
		if err := os.MkdirAll(filepath.Join(startupHome, rel), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cfg := render.LoadConfig()
	cfg.BaseURL = g.target
	cfg.APIKey = syncTestKey
	cfg.DefaultModel = defaultModel
	cfg.Home = startupHome
	cfg.DshHome = filepath.Join(startupHome, ".dsh")
	cfg.CodexHome = filepath.Join(startupHome, ".codex")
	cfg.CodexPath = fakeCodex
	cfg.Stdout = newSyncBuffer()
	cfg.Stderr = newSyncBuffer()
	cfg.Env = []string{
		"HOME=" + startupHome,
		"DSH_HOME=" + filepath.Join(startupHome, ".dsh"),
		"CODEX_HOME=" + filepath.Join(startupHome, ".codex"),
		"PATH=/usr/bin:/bin",
		"MAGPIE_BASE_URL=" + g.target,
		"MAGPIE_API_KEY=" + syncTestKey,
	}
	cfg.SkipClaude = false
	cfg.HTTPClient = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, g.addr)
		},
		TLSClientConfig: &tls.Config{RootCAs: g.pool, ServerName: "magpie.test", MinVersion: tls.VersionTLS12},
	}}
	startup := render.RunDetailed(cfg)
	if len(startup.Warnings) != 0 {
		t.Fatalf("startup render warnings = %v", startup.Warnings)
	}
	for _, step := range startup.Steps {
		if !step.Success {
			t.Fatalf("startup step = %+v", step)
		}
	}

	pageFiles := snapshotSyncToolFiles(t, env.cfg.Home)
	startupFiles := snapshotSyncToolFiles(t, startupHome)
	if len(pageFiles) == 0 {
		t.Fatal("page sync wrote no files")
	}
	claudeFile, exists := pageFiles[filepath.Join(".claude", "settings.json")]
	if !exists {
		t.Fatalf("page sync did not write .claude/settings.json: %v", describeSyncToolFileNames(pageFiles))
	}
	var claudeSettings struct {
		ModelPicker struct {
			Options []struct {
				Model       string `json:"model"`
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
			ReplaceBuiltInOptions bool `json:"replaceBuiltInOptions"`
		} `json:"modelPicker"`
	}
	if err := json.Unmarshal([]byte(claudeFile.content), &claudeSettings); err != nil {
		t.Fatalf("parse Claude settings: %v", err)
	}
	if !claudeSettings.ModelPicker.ReplaceBuiltInOptions {
		t.Fatalf("Claude modelPicker replacement flag = false: %s", claudeFile.content)
	}
	if len(claudeSettings.ModelPicker.Options) != len(wantIDs) {
		t.Fatalf("Claude modelPicker options = %+v, want %v", claudeSettings.ModelPicker.Options, wantIDs)
	}
	for index, option := range claudeSettings.ModelPicker.Options {
		if option.Model != wantIDs[index] || option.Description != "via Magpie" {
			t.Fatalf("Claude modelPicker option %d = %+v, want model %q", index, option, wantIDs[index])
		}
		if option.Label == "" {
			t.Fatalf("Claude modelPicker option %d has empty label", index)
		}
	}
	if claudeSettings.ModelPicker.Options[0].Label != modelName {
		t.Fatalf("Claude modelPicker first label = %q, want %q", claudeSettings.ModelPicker.Options[0].Label, modelName)
	}
	if strings.Contains(claudeFile.content, "behavesAs") {
		t.Fatalf("Claude settings unexpectedly contain behavesAs: %s", claudeFile.content)
	}
	if describeSyncToolFileNames(pageFiles) == nil || strings.Join(describeSyncToolFileNames(pageFiles), ",") != strings.Join(describeSyncToolFileNames(startupFiles), ",") {
		t.Fatalf("file sets differ:\n page: %v\n startup: %v", describeSyncToolFileNames(pageFiles), describeSyncToolFileNames(startupFiles))
	}
	for name, pageFile := range pageFiles {
		startupFile, ok := startupFiles[name]
		if !ok {
			t.Fatalf("startup HOME missing %s", name)
		}
		pageContent := strings.ReplaceAll(pageFile.content, env.cfg.Home, "<HOME>")
		startupContent := strings.ReplaceAll(startupFile.content, startupHome, "<HOME>")
		if pageContent != startupContent {
			t.Fatalf("%s differs:\n page:\n%s\n startup:\n%s", name, pageContent, startupContent)
		}
		if pageFile.mode != startupFile.mode {
			t.Fatalf("%s mode = %v, startup = %v", name, pageFile.mode, startupFile.mode)
		}
	}
}
