package web

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yaofeng/multica-agent/internal/render"
)

func seedSyncCodexCatalog(t *testing.T, home, raw string) {
	t.Helper()
	path := filepath.Join(home, ".codex", "models.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readSyncCodexSlugs(t *testing.T, home string) map[string]map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(home, ".codex", "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode catalog: %v\n%s", err, raw)
	}
	out := make(map[string]map[string]any, len(document.Models))
	for _, entry := range document.Models {
		slug, _ := entry["slug"].(string)
		out[slug] = entry
	}
	return out
}

func syncPreviewTarget(t *testing.T, response SyncPreviewResponse, tool string) render.TargetPlan {
	t.Helper()
	if response.Preview == nil {
		t.Fatalf("missing preview: %+v", response)
	}
	for _, target := range response.Preview.Targets {
		if target.Tool == tool {
			return target
		}
	}
	t.Fatalf("missing %s target in preview: %+v", tool, response.Preview.Targets)
	return render.TargetPlan{}
}

func TestSyncPreviewUnmanagedModelsOverwriteAndTokenBinding(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	seedSyncCodexCatalog(t, env.cfg.Home, `{"models":[
		{"slug":"user/current","display_name":"User Current","priority":1},
		{"slug":"demo/base","display_name":"My Custom Base","custom_field":"keep","priority":2}
	]}`)
	syncQueryAndRefresh(t, srv, session, csrf)

	before := snapshotSyncHome(t, env.cfg.Home)
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"codex"}, []string{"models"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("default preview code=%d payload=%v", code, payload)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
	response := decodeSyncPreview(t, payload)
	if response.ConfirmToken == "" || response.Preview == nil {
		t.Fatalf("default preview = %+v", response)
	}
	if response.Preview.Selection.OverwriteUnmanaged {
		t.Fatal("overwrite_unmanaged must default to false")
	}
	target := syncPreviewTarget(t, response, "codex")
	if !reflect.DeepEqual(target.UnmanagedModels, []string{"user/current", "demo/base"}) {
		t.Fatalf("unmanaged_models = %v", target.UnmanagedModels)
	}

	// Applying the default preview must preserve unmanaged entries; overwrite
	// cannot be added by the client outside the preview token payload.
	applyBody := map[string]any{"confirm_token": response.ConfirmToken, "overwrite_unmanaged": true}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", applyBody)
	if code != http.StatusBadRequest {
		t.Fatalf("apply with forged overwrite code=%d payload=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": response.ConfirmToken})
	if code != http.StatusOK {
		t.Fatalf("default apply code=%d payload=%v", code, payload)
	}
	opID, _ := payload["operation_id"].(string)
	op := waitSyncOperation(t, srv, session, csrf, opID)
	if op["status"] != "done" {
		t.Fatalf("default apply operation = %v", op)
	}
	bySlug := readSyncCodexSlugs(t, env.cfg.Home)
	if bySlug["user/current"] == nil || bySlug["demo/base"] == nil {
		t.Fatalf("default apply removed unmanaged entries: %#v", bySlug)
	}
	if bySlug["demo/base"]["custom_field"] != "keep" {
		t.Fatalf("default apply overwrote unmanaged collision: %#v", bySlug["demo/base"])
	}
	if _, marked := bySlug["demo/base"]["description"]; marked {
		t.Fatalf("default apply added managed marker to unmanaged collision: %#v", bySlug["demo/base"])
	}
	state, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sync.ModelsSnapshot == nil || len(state.Sync.ModelsSnapshot) != 0 {
		t.Fatalf("default snapshot should exclude unmanaged IDs: %#v", state.Sync.ModelsSnapshot)
	}

	overwriteBody := syncBody([]string{"codex"}, []string{"models"}, "demo/base", "")
	overwriteBody["overwrite_unmanaged"] = true
	before = snapshotSyncHome(t, env.cfg.Home)
	code, payload = syncPreviewCall(t, srv, session, csrf, overwriteBody)
	if code != http.StatusOK {
		t.Fatalf("overwrite preview code=%d payload=%v", code, payload)
	}
	assertSyncHomeUnchanged(t, before, snapshotSyncHome(t, env.cfg.Home))
	overwriteResponse := decodeSyncPreview(t, payload)
	if !overwriteResponse.Preview.Selection.OverwriteUnmanaged {
		t.Fatalf("overwrite selection not echoed: %+v", overwriteResponse.Preview.Selection)
	}
	if overwriteResponse.ConfirmToken == response.ConfirmToken {
		t.Fatal("overwrite preview reused default token")
	}
	overwriteTarget := syncPreviewTarget(t, overwriteResponse, "codex")
	if !reflect.DeepEqual(overwriteTarget.UnmanagedModels, []string{"user/current", "demo/base"}) {
		t.Fatalf("overwrite preview unmanaged_models = %v", overwriteTarget.UnmanagedModels)
	}
	foundDel := false
	var removed int
	for _, file := range overwriteTarget.Files {
		removed += file.Removed
		for _, row := range file.Rows {
			if row.Kind == "del" && strings.Contains(row.Label, "user/current") {
				foundDel = true
			}
		}
	}
	if !foundDel || removed == 0 {
		t.Fatalf("overwrite preview missing deleted unmanaged rows: removed=%d rows=%+v", removed, overwriteTarget.Files)
	}

	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": overwriteResponse.ConfirmToken})
	if code != http.StatusOK {
		t.Fatalf("overwrite apply code=%d payload=%v", code, payload)
	}
	opID, _ = payload["operation_id"].(string)
	op = waitSyncOperation(t, srv, session, csrf, opID)
	if op["status"] != "done" {
		t.Fatalf("overwrite apply operation = %v", op)
	}
	bySlug = readSyncCodexSlugs(t, env.cfg.Home)
	if bySlug["user/current"] != nil {
		t.Fatalf("overwrite kept unmanaged user/current: %#v", bySlug)
	}
	if bySlug["demo/base"] == nil || bySlug["demo/base"]["description"] != "Magpie gateway model demo/base" {
		t.Fatalf("overwrite did not replace unmanaged collision with managed entry: %#v", bySlug["demo/base"])
	}
	if bySlug["demo/base"]["display_name"] != "基础模型" {
		t.Fatalf("overwrite did not apply gateway metadata: %#v", bySlug["demo/base"])
	}
	state, err = srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Sync.ModelsSnapshot) != 1 || state.Sync.ModelsSnapshot[0].ID != "demo/base" {
		t.Fatalf("overwrite snapshot = %#v", state.Sync.ModelsSnapshot)
	}
}

func TestSyncConsecutiveRunsPreserveUnmanagedCollisionWhenGatewayDropsID(t *testing.T) {
	var modelsBody atomic.Value
	modelsBody.Store(magpieTestModelsBody)
	defaultHandler := magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody)
	g := newMagpieTestGateway(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/v1/models") {
			magpieWriteJSON(w, http.StatusOK, modelsBody.Load().(string))
			return
		}
		defaultHandler(w, r)
	})
	srv, env := startSyncTestEnv(t, g, nil)
	session, csrf := newBAPISession(t, srv)
	seedSyncCodexCatalog(t, env.cfg.Home, `{"models":[
		{"slug":"demo/base","display_name":"My Custom Base","custom_field":"keep","priority":1}
	]}`)
	syncQueryAndRefresh(t, srv, session, csrf)

	// First sync: gateway has demo/base, colliding with an unmarked entry.
	code, payload := syncPreviewCall(t, srv, session, csrf, syncBody([]string{"codex"}, []string{"models"}, "demo/base", ""))
	if code != http.StatusOK {
		t.Fatalf("first preview code=%d payload=%v", code, payload)
	}
	first := decodeSyncPreview(t, payload)
	firstTarget := syncPreviewTarget(t, first, "codex")
	if !reflect.DeepEqual(firstTarget.UnmanagedModels, []string{"demo/base"}) {
		t.Fatalf("first unmanaged = %v", firstTarget.UnmanagedModels)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": first.ConfirmToken})
	if code != http.StatusOK {
		t.Fatalf("first apply code=%d payload=%v", code, payload)
	}
	op := waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	if op["status"] != "done" {
		t.Fatalf("first apply operation = %v", op)
	}
	state, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if state.Sync.ModelsSnapshot == nil || len(state.Sync.ModelsSnapshot) != 0 {
		t.Fatalf("first snapshot must exclude unmanaged collision: %#v", state.Sync.ModelsSnapshot)
	}
	bySlug := readSyncCodexSlugs(t, env.cfg.Home)
	if bySlug["demo/base"] == nil || bySlug["demo/base"]["custom_field"] != "keep" {
		t.Fatalf("first apply touched unmanaged collision: %#v", bySlug)
	}
	if _, marked := bySlug["demo/base"]["description"]; marked {
		t.Fatalf("first apply marked unmanaged collision: %#v", bySlug)
	}

	// Second sync: gateway removes demo/base and adds another model. The
	// unmarked third-party demo/base entry must survive.
	modelsBody.Store(`{"data":[{"id":"other/model","display_name":"Other Model","context_window":8192}]}`)
	code, payload = syncPreviewCall(t, srv, session, csrf, syncBody([]string{"codex"}, []string{"models"}, "other/model", ""))
	if code != http.StatusOK {
		t.Fatalf("second preview code=%d payload=%v", code, payload)
	}
	second := decodeSyncPreview(t, payload)
	secondTarget := syncPreviewTarget(t, second, "codex")
	if !reflect.DeepEqual(secondTarget.UnmanagedModels, []string{"demo/base"}) {
		t.Fatalf("second unmanaged = %v", secondTarget.UnmanagedModels)
	}
	for _, file := range secondTarget.Files {
		for _, row := range file.Rows {
			if row.Kind == "del" && strings.Contains(row.Label, "demo/base") {
				t.Fatalf("second preview proposed deleting unmanaged collision: %+v", row)
			}
		}
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/sync/apply", map[string]any{"confirm_token": second.ConfirmToken})
	if code != http.StatusOK {
		t.Fatalf("second apply code=%d payload=%v", code, payload)
	}
	op = waitSyncOperation(t, srv, session, csrf, payload["operation_id"].(string))
	if op["status"] != "done" {
		t.Fatalf("second apply operation = %v", op)
	}
	bySlug = readSyncCodexSlugs(t, env.cfg.Home)
	if bySlug["demo/base"] == nil || bySlug["demo/base"]["custom_field"] != "keep" {
		t.Fatalf("second apply deleted or changed unmanaged collision: %#v", bySlug)
	}
	if _, marked := bySlug["demo/base"]["description"]; marked {
		t.Fatalf("second apply marked unmanaged collision: %#v", bySlug)
	}
	if bySlug["other/model"] == nil || bySlug["other/model"]["description"] != "Magpie gateway model other/model" {
		t.Fatalf("second apply did not add managed model: %#v", bySlug)
	}
	state, err = srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Sync.ModelsSnapshot) != 1 || state.Sync.ModelsSnapshot[0].ID != "other/model" {
		t.Fatalf("second snapshot = %#v", state.Sync.ModelsSnapshot)
	}
}

func TestSyncTokenPayloadBindsOverwriteUnmanaged(t *testing.T) {
	left := syncTokenPayload{
		Targets: []string{"codex"}, Contents: []string{"models"}, DefaultModel: "demo/base",
		ChangeDefault: true, OverwriteUnmanaged: false,
		ModelSnapshot: "hash", FileFingerprint: "fingerprint",
	}
	right := left
	right.OverwriteUnmanaged = true
	if syncTokenPayloadsEqual(left, right) {
		t.Fatal("token payload equality ignored overwrite_unmanaged")
	}
	selection := parseSyncSelectionForTest(t, []string{"codex"}, []string{"models"}, "demo/base", true)
	roundTrip := syncSelectionFromPayload(syncTokenPayloadFor(selection, left.Connection, left.ModelSnapshot, left.FileFingerprint))
	if !roundTrip.OverwriteUnmanaged {
		t.Fatal("overwrite_unmanaged was lost in token round trip")
	}
}

func parseSyncSelectionForTest(t *testing.T, targets, contents []string, defaultModel string, overwrite bool) syncSelection {
	t.Helper()
	selection, err := parseSyncSelection(targets, contents, defaultModel, overwrite)
	if err != nil {
		t.Fatalf("parseSyncSelection: %v", err)
	}
	return selection
}
