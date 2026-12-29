package render

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func stringPointer(value string) *string { return &value }
func intPointer(value int) *int          { return &value }

func requireBool(t *testing.T, root any, path string, want bool, label string) {
	t.Helper()
	value := valueAt(t, root, path)
	typed, ok := value.(bool)
	if !ok || typed != want {
		t.Errorf("%s: got %#v want %v", label, value, want)
	}
}

func modelServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/v1/models" {
			writer.WriteHeader(http.StatusNotFound)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		_, _ = writer.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func codexCatalogModels(t *testing.T, home string) map[string]*Map {
	t.Helper()
	catalog := loadJSONFile(t, filepath.Join(home, ".codex", "models.json"))
	raw, _ := catalog.Get("models")
	items, _ := raw.([]any)
	out := make(map[string]*Map, len(items))
	for _, item := range items {
		entry, ok := item.(*Map)
		if !ok {
			t.Fatalf("catalog item is %T, want object", item)
		}
		slug, _ := entry.GetString("slug")
		out[slug] = entry
	}
	return out
}

func setClaudePicker(t *testing.T, home, rawPicker string) {
	t.Helper()
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	settings := loadJSONFile(t, settingsPath)
	picker, err := parseJSONOrdered([]byte(rawPicker))
	if err != nil {
		t.Fatalf("parse modelPicker: %v", err)
	}
	settings.Set("modelPicker", picker)
	writeJSONFile(t, settingsPath, settings)
}

func claudePickerOptions(t *testing.T, home string) []*Map {
	t.Helper()
	settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
	raw, ok := getPath(settings, "modelPicker.options")
	if !ok {
		return nil
	}
	items, _ := raw.([]any)
	out := make([]*Map, 0, len(items))
	for _, item := range items {
		option, ok := item.(*Map)
		if !ok {
			t.Fatalf("modelPicker option is %T, want object", item)
		}
		out = append(out, option)
	}
	return out
}

func claudeOptionModels(t *testing.T, home string) []string {
	t.Helper()
	options := claudePickerOptions(t, home)
	out := make([]string, 0, len(options))
	for _, option := range options {
		model, _ := option.GetString("model")
		out = append(out, model)
	}
	return out
}

func dshMagpieModels(t *testing.T, home string) []any {
	t.Helper()
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	llm := entries["llm-pi-ai"]
	if llm == nil {
		t.Fatal("missing llm-pi-ai entry")
	}
	value, ok := getPath(llm, "config.providers.magpie.models")
	if !ok || value == nil {
		return nil
	}
	models, _ := value.([]any)
	return models
}

func dshZhongshuModelIDs(t *testing.T, home string) []string {
	t.Helper()
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	value, ok := getPath(entries["llm-pi-ai"], "config.providers.zhongshu.models")
	if !ok {
		t.Fatal("missing zhongshu models")
	}
	list, _ := value.([]any)
	out := make([]string, 0, len(list))
	for _, raw := range list {
		switch typed := raw.(type) {
		case string:
			out = append(out, typed)
		case *Map:
			id, _ := typed.GetString("id")
			out = append(out, id)
		}
	}
	return out
}

func TestDSHStrictModelSyncReplacesListAndPreservesOtherConfig(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	input := syncInput([]string{"dsh"}, []string{"models"}, false)
	input.Models = []Model{{ID: "gateway/one", DisplayName: stringPointer("Gateway One"), ContextWindow: intPointer(8192)}, {ID: "gateway/two"}}
	input.DefaultModel = ""
	plan, err := Plan(cfg, input)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	target := planTarget(plan, "dsh")
	if target.Tool == "" || target.Blocked {
		t.Fatalf("dsh target = %+v", target)
	}
	result := Apply(cfg, plan, ApplyOptions{SkipClaude: true})
	if got := targetStatus(result, "dsh"); got != "written" {
		t.Fatalf("dsh apply status = %q result=%+v", got, result)
	}
	models := dshMagpieModels(t, home)
	if len(models) != 2 {
		t.Fatalf("dsh strict models = %#v, want 2", models)
	}
	first, _ := models[0].(*Map)
	requireString(t, first, "id", "gateway/one", "strict first model")
	requireNumber(t, first, "contextWindow", 8192, "strict metadata")
	second, _ := models[1].(*Map)
	requireString(t, second, "id", "gateway/two", "strict second model")
	if got := dshZhongshuModelIDs(t, home); !reflect.DeepEqual(got, []string{"zs-model"}) {
		t.Fatalf("other provider models = %v, want zs-model", got)
	}
	entries := yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	requireNumber(t, entries["llm-pi-ai"], "config.providers.magpie.retryPolicy.maxRetries", 5, "non-models magpie config preserved")
	text := readFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	for _, stale := range []string{"user/magpie-only-model", "group/deepseek-v4.1-flash"} {
		if strings.Contains(text, stale) {
			t.Errorf("strict DSH sync kept stale model %s:\n%s", stale, text)
		}
	}
	for _, comment := range []string{"# user profile comment: keep me", "# user comment between entries: keep me"} {
		if !strings.Contains(text, comment) {
			t.Errorf("DSH comment lost %q:\n%s", comment, text)
		}
	}

	// A legal empty gateway list clears magpie.models without touching other providers.
	emptyPlanInput := syncInput([]string{"dsh"}, []string{"models"}, false)
	emptyPlanInput.Models = []Model{}
	emptyPlanInput.DefaultModel = ""
	emptyPlan, err := Plan(cfg, emptyPlanInput)
	if err != nil {
		t.Fatalf("Plan empty: %v", err)
	}
	if got := targetStatus(Apply(cfg, emptyPlan, ApplyOptions{SkipClaude: true}), "dsh"); got != "written" {
		t.Fatalf("empty dsh apply status = %q", got)
	}
	if models := dshMagpieModels(t, home); len(models) != 0 {
		t.Fatalf("legal empty list left models: %#v", models)
	}
	if got := dshZhongshuModelIDs(t, home); !reflect.DeepEqual(got, []string{"zs-model"}) {
		t.Fatalf("other provider models on empty clear = %v, want zs-model", got)
	}
	entries = yamlEntries(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"))
	requireNumber(t, entries["llm-pi-ai"], "config.providers.magpie.retryPolicy.maxRetries", 5, "magpie config preserved on empty clear")
}

func TestGatewayFailureOrInvalidResponseNeverDeletesModels(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "http failure", status: http.StatusInternalServerError, body: `{"error":"boom"}`},
		{name: "invalid json", status: http.StatusOK, body: `not-json`},
		{name: "non-empty list without valid models", status: http.StatusOK, body: `{"data":[{"foo":"bar"}]}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTest(t)
			setClaudePicker(t, home, `{"options":[{"model":"stale-model","label":"Stale","description":"via Magpie"},{"model":"custom/model","label":"Custom","description":"user"}],"replaceBuiltInOptions":false}`)
			server := modelServer(t, tc.status, tc.body)
			_, stderr, code := renderConfig(t, server.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if !strings.Contains(strings.ToLower(stderr), "warning") {
				t.Fatalf("expected warning, got %q", stderr)
			}
			models := dshMagpieModels(t, home)
			foundUser, foundDefault := false, false
			for _, raw := range models {
				entry, _ := raw.(*Map)
				id, _ := entry.GetString("id")
				if id == "user/magpie-only-model" {
					foundUser = true
				}
				if id == testDefault {
					foundDefault = true
				}
			}
			if !foundUser || !foundDefault {
				t.Fatalf("fetch failure deleted DSH models: %#v", models)
			}
			bySlug := codexCatalogModels(t, home)
			if bySlug[testDefault] == nil || bySlug["user/current"] == nil {
				t.Fatalf("fetch failure deleted Codex catalog entries: %#v", bySlug)
			}
			if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"stale-model", "custom/model"}) {
				t.Fatalf("fetch failure changed Claude picker: %v", got)
			}
		})
	}
}

func TestLegalEmptyModelListClearsOnlyOwnedEntries(t *testing.T) {
	home := setupTest(t)
	setClaudePicker(t, home, `{"options":[{"model":"stale-model","label":"Stale","description":"via Magpie"},{"model":"custom/model","label":"Custom","description":"user"}],"replaceBuiltInOptions":false}`)
	server := modelServer(t, http.StatusOK, `{"data":[]}`)
	_, stderr, code := renderConfig(t, server.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if strings.Contains(stderr, "model list is unavailable") {
		t.Fatalf("legal empty list should not be a fetch failure: %s", stderr)
	}
	models := dshMagpieModels(t, home)
	if len(models) != 0 {
		t.Fatalf("legal empty list left DSH models: %#v", models)
	}
	bySlug := codexCatalogModels(t, home)
	if bySlug[testDefault] != nil {
		t.Errorf("legal empty list kept managed Codex entry %s", testDefault)
	}
	if bySlug["user/current"] == nil || bySlug["gpt-6.2-sol"] == nil {
		t.Errorf("legal empty list removed unmanaged Codex entries: %#v", bySlug)
	}
	if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"custom/model"}) {
		t.Fatalf("legal empty list Claude options = %v, want only custom option", got)
	}
	options := claudePickerOptions(t, home)
	requireString(t, options[0], "label", "Custom", "unmanaged Claude option preserved")
	if !strings.Contains(stderr, "default model") {
		t.Errorf("expected missing default model warning, got %q", stderr)
	}
}

func TestDefaultModelAbsentIsNotInjectedAndOnlyWarns(t *testing.T) {
	home := setupTest(t)
	server := modelServer(t, http.StatusOK, `{"data":[{"id":"other/model","display_name":"Other Model","context_window":4096}]}`)
	_, stderr, code := renderConfig(t, server.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if !IsDefaultModelMissingWarning(strings.TrimPrefix(strings.TrimSpace(stderr), "[magpie] warning: ")) && !strings.Contains(stderr, "default model") {
		t.Fatalf("missing default warning: %q", stderr)
	}
	models := dshMagpieModels(t, home)
	ids := make([]string, 0, len(models))
	for _, raw := range models {
		entry, _ := raw.(*Map)
		id, _ := entry.GetString("id")
		ids = append(ids, id)
	}
	if !reflect.DeepEqual(ids, []string{"other/model"}) {
		t.Fatalf("DSH models = %v, want gateway list without default", ids)
	}
	bySlug := codexCatalogModels(t, home)
	if bySlug[testDefault] != nil || bySlug["other/model"] == nil {
		t.Fatalf("Codex catalog should reflect gateway only: %#v", bySlug)
	}
	if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"other/model"}) {
		t.Fatalf("Claude options = %v, want gateway list without default", got)
	}
}

func writeCodexCatalog(t *testing.T, home, raw string) {
	t.Helper()
	path := filepath.Join(home, ".codex", "models.json")
	if err := os.WriteFile(path, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestCodexOwnershipMarkerSnapshotUnmanagedAndOverwrite(t *testing.T) {
	t.Run("default preserves unmanaged and deletes only owned models", func(t *testing.T) {
		home := setupTest(t)
		writeCodexCatalog(t, home, `{"models":[
			{"slug":"marked-old","display_name":"Marked Old","description":"Magpie gateway model marked-old","context_window":1,"priority":1},
			{"slug":"snap-old","display_name":"Snap Old","priority":2},
			{"slug":"unmanaged-same","display_name":"Unmanaged Same","custom_field":"keep","priority":3},
			{"slug":"custom-only","display_name":"Custom Only","priority":4}
		]}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"codex"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.PreviousModels = []Model{{ID: "snap-old"}}
		input.Models = []Model{
			{ID: "unmanaged-same", DisplayName: stringPointer("Upstream Same")},
			{ID: "snap-old", DisplayName: stringPointer("Snap Updated"), ContextWindow: intPointer(65536)},
			{ID: "fresh/model", DisplayName: stringPointer("Fresh")},
		}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		target := planTarget(plan, "codex")
		if target.Tool == "" {
			t.Fatalf("missing codex target: %+v", plan.Targets)
		}
		if !reflect.DeepEqual(target.UnmanagedModels, []string{"unmanaged-same", "custom-only"}) {
			t.Fatalf("unmanaged models = %v", target.UnmanagedModels)
		}
		var catalogFile *FilePlan
		for index := range target.Files {
			if strings.HasSuffix(target.Files[index].Path, "models.json") {
				catalogFile = &target.Files[index]
			}
		}
		if catalogFile == nil {
			t.Fatalf("catalog file missing: %+v", target.Files)
		}
		if catalogFile.Removed != 1 {
			t.Fatalf("catalog removed = %d, want 1: %+v", catalogFile.Removed, catalogFile)
		}
		foundDel := false
		for _, row := range catalogFile.Rows {
			if row.Kind == "del" && strings.Contains(row.Label, "marked-old") {
				foundDel = true
			}
			for _, stale := range []string{"marked-old", "snap-old"} {
				if row.Kind == "del" && strings.Contains(row.Label, stale) {
					// Removed model labels must identify the deleted entry.
					foundDel = true
				}
			}
		}
		if !foundDel {
			t.Fatalf("missing deleted model diff row: %+v", catalogFile.Rows)
		}
		snapshot := plan.SnapshotModels()
		snapshotIDs := make([]string, 0, len(snapshot))
		for _, model := range snapshot {
			snapshotIDs = append(snapshotIDs, model.ID)
		}
		if !reflect.DeepEqual(snapshotIDs, []string{"snap-old", "fresh/model"}) {
			t.Fatalf("snapshot ids = %v, want conflict excluded", snapshotIDs)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
			t.Fatalf("codex apply status = %q", got)
		}
		bySlug := codexCatalogModels(t, home)
		if bySlug["marked-old"] != nil {
			t.Error("marked stale entry was not removed")
		}
		if bySlug["unmanaged-same"] == nil || bySlug["custom-only"] == nil {
			t.Fatalf("unmanaged entries were removed: %#v", bySlug)
		}
		requireString(t, bySlug["unmanaged-same"], "display_name", "Unmanaged Same", "unmanaged collision not overwritten")
		requireString(t, bySlug["unmanaged-same"], "custom_field", "keep", "unmanaged field preserved")
		requireString(t, bySlug["snap-old"], "description", "Magpie gateway model snap-old", "managed update persists marker")
		requireString(t, bySlug["snap-old"], "display_name", "Snap Updated", "managed update display_name")
		requireNumber(t, bySlug["snap-old"], "context_window", 65536, "managed update context")
		requireString(t, bySlug["fresh/model"], "description", "Magpie gateway model fresh/model", "new entry marker")
		requireString(t, bySlug["fresh/model"], "display_name", "Fresh", "new entry display")
	})

	t.Run("first sync without snapshot recognizes marker only", func(t *testing.T) {
		home := setupTest(t)
		writeCodexCatalog(t, home, `{"models":[
			{"slug":"marked-old","display_name":"Marked Old","description":"Magpie gateway model marked-old","priority":1},
			{"slug":"unmarked-old","display_name":"Unmarked Old","priority":2}
		]}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"codex"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.Models = []Model{{ID: "fresh/model"}}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		target := planTarget(plan, "codex")
		if target.Tool == "" {
			t.Fatalf("missing codex target: %+v", plan.Targets)
		}
		if !reflect.DeepEqual(target.UnmanagedModels, []string{"unmarked-old"}) {
			t.Fatalf("unmanaged models = %v, want unmarked-old only", target.UnmanagedModels)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
			t.Fatalf("codex apply status = %q", got)
		}
		bySlug := codexCatalogModels(t, home)
		if bySlug["marked-old"] != nil {
			t.Error("marker-recognized stale entry was not removed")
		}
		if bySlug["unmarked-old"] == nil {
			t.Error("first sync without snapshot should preserve unmarked entry")
		}
	})

	t.Run("overwrite removes unmanaged and snapshot includes all fetched", func(t *testing.T) {
		home := setupTest(t)
		writeCodexCatalog(t, home, `{"models":[
			{"slug":"unmanaged-same","display_name":"Unmanaged Same","custom_field":"keep","priority":1},
			{"slug":"custom-only","display_name":"Custom Only","priority":2}
		]}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"codex"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.OverwriteUnmanaged = true
		input.Models = []Model{{ID: "unmanaged-same", DisplayName: stringPointer("Upstream Same")}, {ID: "fresh/model"}}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		snapshot := plan.SnapshotModels()
		snapshotIDs := make([]string, 0, len(snapshot))
		for _, model := range snapshot {
			snapshotIDs = append(snapshotIDs, model.ID)
		}
		if !reflect.DeepEqual(snapshotIDs, []string{"unmanaged-same", "fresh/model"}) {
			t.Fatalf("overwrite snapshot ids = %v", snapshotIDs)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
			t.Fatalf("codex apply status = %q", got)
		}
		bySlug := codexCatalogModels(t, home)
		if bySlug["custom-only"] != nil {
			t.Error("overwrite kept unmanaged-only entry")
		}
		requireString(t, bySlug["unmanaged-same"], "display_name", "Upstream Same", "overwrite replaced unmanaged collision")
		requireString(t, bySlug["unmanaged-same"], "description", "Magpie gateway model unmanaged-same", "overwrite persisted marker")
	})

	t.Run("legal empty removes managed and preserves unmanaged", func(t *testing.T) {
		home := setupTest(t)
		writeCodexCatalog(t, home, `{"models":[
			{"slug":"managed","display_name":"Managed","description":"Magpie gateway model managed","priority":1},
			{"slug":"unmanaged","display_name":"Unmanaged","priority":2}
		]}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"codex"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.Models = []Model{}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		snapshot := plan.SnapshotModels()
		if snapshot == nil || len(snapshot) != 0 {
			t.Fatalf("legal empty snapshot = %#v, want non-nil empty", snapshot)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
			t.Fatalf("codex apply status = %q", got)
		}
		bySlug := codexCatalogModels(t, home)
		if bySlug["managed"] != nil || bySlug["unmanaged"] == nil {
			t.Fatalf("legal empty catalog = %#v", bySlug)
		}
	})
}

func TestCodexConsecutiveSyncPreservesUnmanagedCollision(t *testing.T) {
	home := setupTest(t)
	writeCodexCatalog(t, home, `{"models":[
		{"slug":"collision/model","display_name":"Third Party Collision","custom_field":"keep","priority":1}
	]}`)
	cfg := syncPlanConfig(t, home)
	firstInput := syncInput([]string{"codex"}, []string{"models"}, false)
	firstInput.DefaultModel = ""
	firstInput.Models = []Model{{ID: "collision/model", DisplayName: stringPointer("Gateway Collision")}, {ID: "other/model", DisplayName: stringPointer("Other")}}
	firstPlan, err := Plan(cfg, firstInput)
	if err != nil {
		t.Fatalf("first Plan: %v", err)
	}
	firstTarget := planTarget(firstPlan, "codex")
	if !reflect.DeepEqual(firstTarget.UnmanagedModels, []string{"collision/model"}) {
		t.Fatalf("first unmanaged models = %v", firstTarget.UnmanagedModels)
	}
	firstSnapshot := firstPlan.SnapshotModels()
	firstSnapshotIDs := make([]string, 0, len(firstSnapshot))
	for _, model := range firstSnapshot {
		firstSnapshotIDs = append(firstSnapshotIDs, model.ID)
	}
	if !reflect.DeepEqual(firstSnapshotIDs, []string{"other/model"}) {
		t.Fatalf("first snapshot ids = %v, want collision excluded", firstSnapshotIDs)
	}
	if got := targetStatus(Apply(cfg, firstPlan, ApplyOptions{SkipClaude: true}), "codex"); got != "written" {
		t.Fatalf("first apply status = %q", got)
	}
	bySlug := codexCatalogModels(t, home)
	if bySlug["collision/model"] == nil {
		t.Fatal("first sync removed unmanaged collision entry")
	}
	requireString(t, bySlug["collision/model"], "display_name", "Third Party Collision", "unmanaged collision unchanged")
	requireString(t, bySlug["collision/model"], "custom_field", "keep", "unmanaged collision field unchanged")
	if _, marked := bySlug["collision/model"].Get("description"); marked {
		t.Fatal("first sync added marker to unmanaged collision")
	}
	if bySlug["other/model"] == nil {
		t.Fatal("first sync did not add managed model")
	}

	// Second sync uses the persisted snapshot and gateway has removed the colliding ID.
	secondInput := syncInput([]string{"codex"}, []string{"models"}, false)
	secondInput.DefaultModel = ""
	secondInput.PreviousModels = firstSnapshot
	secondInput.Models = []Model{{ID: "other/model", DisplayName: stringPointer("Other")}}
	secondPlan, err := Plan(cfg, secondInput)
	if err != nil {
		t.Fatalf("second Plan: %v", err)
	}
	secondSnapshot := secondPlan.SnapshotModels()
	secondSnapshotIDs := make([]string, 0, len(secondSnapshot))
	for _, model := range secondSnapshot {
		secondSnapshotIDs = append(secondSnapshotIDs, model.ID)
	}
	if !reflect.DeepEqual(secondSnapshotIDs, []string{"other/model"}) {
		t.Fatalf("second snapshot ids = %v", secondSnapshotIDs)
	}
	if got := targetStatus(Apply(cfg, secondPlan, ApplyOptions{SkipClaude: true}), "codex"); got != "unchanged" {
		t.Fatalf("second apply status = %q", got)
	}
	bySlug = codexCatalogModels(t, home)
	if bySlug["collision/model"] == nil {
		t.Fatalf("second sync removed unmanaged collision entry after gateway removal: %#v", bySlug)
	}
	requireString(t, bySlug["collision/model"], "custom_field", "keep", "unmanaged collision preserved on second sync")
	if bySlug["other/model"] == nil {
		t.Fatalf("second sync removed managed model: %#v", bySlug)
	}
}

func TestPlanFingerprintBindsOverwriteFlag(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	base := syncInput([]string{"dsh"}, []string{"models"}, false)
	base.DefaultModel = ""
	base.Models = []Model{{ID: "gateway/one"}}
	defaultPlan, err := Plan(cfg, base)
	if err != nil {
		t.Fatalf("default Plan: %v", err)
	}
	overwriteInput := base
	overwriteInput.OverwriteUnmanaged = true
	overwritePlan, err := Plan(cfg, overwriteInput)
	if err != nil {
		t.Fatalf("overwrite Plan: %v", err)
	}
	if defaultPlan.FileFingerprint() == overwritePlan.FileFingerprint() {
		t.Fatal("FileFingerprint ignored overwrite_unmanaged")
	}
}

func TestClaudePreservesNonMagpieSnapshotOwnershipAndOverwrite(t *testing.T) {
	t.Run("default preserves unmanaged and removes owned", func(t *testing.T) {
		home := setupTest(t)
		setClaudePicker(t, home, `{"options":[
			{"model":"custom/model","label":"Custom","description":"user"},
			{"model":"stale-magpie","label":"Stale","description":"via Magpie"},
			{"model":"snap/model","label":"Snap","description":"personal"}
		],"replaceBuiltInOptions":false,"customPickerField":true}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"claude"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.PreviousModels = []Model{{ID: "snap/model"}}
		input.Models = []Model{{ID: "custom/model", DisplayName: stringPointer("Upstream Custom")}, {ID: "fresh/model", DisplayName: stringPointer("Fresh")}}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		target := planTarget(plan, "claude")
		if target.Tool == "" {
			t.Fatalf("missing claude target: %+v", plan.Targets)
		}
		if !reflect.DeepEqual(target.UnmanagedModels, []string{"custom/model"}) {
			t.Fatalf("unmanaged Claude options = %v", target.UnmanagedModels)
		}
		var removedRows int
		for _, file := range target.Files {
			removedRows += file.Removed
			for _, row := range file.Rows {
				if row.Kind == "del" {
					if !strings.Contains(row.Label, "stale-magpie") && !strings.Contains(row.Label, "snap/model") {
						t.Errorf("unexpected deleted row: %+v", row)
					}
				}
			}
		}
		if removedRows == 0 {
			t.Fatal("expected removed rows for stale managed Claude options")
		}
		snapshot := plan.SnapshotModels()
		snapshotIDs := make([]string, 0, len(snapshot))
		for _, model := range snapshot {
			snapshotIDs = append(snapshotIDs, model.ID)
		}
		if !reflect.DeepEqual(snapshotIDs, []string{"fresh/model"}) {
			t.Fatalf("snapshot ids = %v, want conflict excluded", snapshotIDs)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{}), "claude"); got != "written" {
			t.Fatalf("claude apply status = %q result=%+v", got, plan.Targets)
		}
		if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"custom/model", "fresh/model"}) {
			t.Fatalf("Claude options after sync = %v", got)
		}
		options := claudePickerOptions(t, home)
		requireString(t, options[0], "label", "Custom", "unmanaged option preserved")
		requireString(t, options[1], "description", "via Magpie", "fresh option marker")
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		requireBool(t, settings, "modelPicker.customPickerField", true, "custom picker field preserved")
		requireBool(t, settings, "modelPicker.replaceBuiltInOptions", true, "built-in options replaced")
	})

	t.Run("overwrite removes unmanaged and snapshot includes all fetched", func(t *testing.T) {
		home := setupTest(t)
		setClaudePicker(t, home, `{"options":[
			{"model":"custom/model","label":"Custom","description":"user"},
			{"model":"stale-magpie","label":"Stale","description":"via Magpie"}
		],"replaceBuiltInOptions":false}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"claude"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.OverwriteUnmanaged = true
		input.Models = []Model{{ID: "custom/model", DisplayName: stringPointer("Upstream Custom")}, {ID: "fresh/model"}}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		snapshot := plan.SnapshotModels()
		snapshotIDs := make([]string, 0, len(snapshot))
		for _, model := range snapshot {
			snapshotIDs = append(snapshotIDs, model.ID)
		}
		if !reflect.DeepEqual(snapshotIDs, []string{"custom/model", "fresh/model"}) {
			t.Fatalf("overwrite snapshot ids = %v", snapshotIDs)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{}), "claude"); got != "written" {
			t.Fatalf("claude apply status = %q", got)
		}
		if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"custom/model", "fresh/model"}) {
			t.Fatalf("overwrite Claude options = %v", got)
		}
		options := claudePickerOptions(t, home)
		requireString(t, options[0], "description", "via Magpie", "overwrite marks custom entry as managed")
		requireString(t, options[0], "label", "Upstream Custom", "overwrite uses gateway label")
	})

	t.Run("legal empty clears owned and keeps custom", func(t *testing.T) {
		home := setupTest(t)
		setClaudePicker(t, home, `{"options":[
			{"model":"custom/model","label":"Custom","description":"user"},
			{"model":"stale-magpie","label":"Stale","description":"via Magpie"}
		],"replaceBuiltInOptions":false}`)
		cfg := syncPlanConfig(t, home)
		input := syncInput([]string{"claude"}, []string{"models"}, false)
		input.DefaultModel = ""
		input.Models = []Model{}
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan: %v", err)
		}
		if snapshot := plan.SnapshotModels(); snapshot == nil || len(snapshot) != 0 {
			t.Fatalf("legal empty snapshot = %#v, want non-nil empty", snapshot)
		}
		if got := targetStatus(Apply(cfg, plan, ApplyOptions{}), "claude"); got != "written" {
			t.Fatalf("claude apply status = %q", got)
		}
		if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"custom/model"}) {
			t.Fatalf("legal empty Claude options = %v", got)
		}
		settings := loadJSONFile(t, filepath.Join(home, ".claude", "settings.json"))
		requireBool(t, settings, "modelPicker.replaceBuiltInOptions", true, "empty clear still replaces built-ins")
	})

	t.Run("fetch failure leaves existing picker unchanged", func(t *testing.T) {
		home := setupTest(t)
		setClaudePicker(t, home, `{"options":[
			{"model":"custom/model","label":"Custom","description":"user"},
			{"model":"stale-magpie","label":"Stale","description":"via Magpie"}
		],"replaceBuiltInOptions":false}`)
		server := modelServer(t, http.StatusInternalServerError, `{"error":"boom"}`)
		_, stderr, code := renderConfig(t, server.URL)
		if code != 0 {
			t.Fatalf("exit code %d: %s", code, stderr)
		}
		if !strings.Contains(stderr, "modelPicker") {
			t.Fatalf("expected preserved modelPicker warning, got %q", stderr)
		}
		if got := claudeOptionModels(t, home); !reflect.DeepEqual(got, []string{"custom/model", "stale-magpie"}) {
			t.Fatalf("fetch failure changed Claude options: %v", got)
		}
	})
}
