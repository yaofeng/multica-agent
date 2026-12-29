package render

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSyncPlanFingerprintIgnoresDataOrder(t *testing.T) {
	paths := []string{
		"/home/.dsh/profiles/acp/cordis.patch.yml",
		"/home/.dsh/profiles/dsh-tui/cordis.patch.yml",
		"/home/.dsh/profiles/multica/cordis.patch.yml",
		"/home/.dsh/profiles/web/cordis.patch.yml",
	}
	build := func(order []string) string {
		data := newToolPlanData("dsh")
		for _, path := range paths {
			data.existed[path] = true
			data.oldHashes[path] = "oldhash-" + filepath.Base(filepath.Dir(path))
			data.desired[path] = fileTransactionEntry{path: path, text: "providers: {}\n" + path, newMode: 0o644}
			data.files[path] = &FilePlan{Path: path, Existed: true, Changed: true}
		}
		data.order = append([]string(nil), order...)
		plan := &SyncPlan{
			Input:   PlanInput{Targets: []string{"dsh"}, Contents: []string{"models"}},
			Targets: []TargetPlan{{Tool: "dsh", Files: []FilePlan{{Path: paths[0]}}}},
			data:    map[string]*toolPlanData{"dsh": data},
		}
		plan.computeFingerprint()
		return plan.FileFingerprint()
	}

	forward := append([]string(nil), paths...)
	reversed := make([]string, len(paths))
	for index := range paths {
		reversed[index] = paths[len(paths)-1-index]
	}
	rotated := append(append([]string(nil), paths[1:]...), paths[0])

	first := build(forward)
	if first == "" {
		t.Fatal("empty fingerprint")
	}
	if got := build(reversed); got != first {
		t.Fatalf("fingerprint depends on data.order: reversed=%s forward=%s", got, first)
	}
	if got := build(rotated); got != first {
		t.Fatalf("fingerprint depends on data.order: rotated=%s forward=%s", got, first)
	}
}

func TestPlanMultiDSHProfileOrderAndFingerprintStable(t *testing.T) {
	home := setupTest(t)
	cfg := syncPlanConfig(t, home)
	profilesRoot := filepath.Join(home, ".dsh", "profiles")
	profileText := readFile(t, filepath.Join(profilesRoot, "multica", "cordis.patch.yml"))
	profileNames := []string{"acp", "dsh-tui", "multica", "web"}
	for _, name := range []string{"acp", "dsh-tui", "web"} {
		directory := filepath.Join(profilesRoot, name)
		if err := os.MkdirAll(directory, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "package.json"), []byte(dshEligiblePackageJSON()), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(directory, "cordis.patch.yml"), []byte(profileText), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	input := syncInput([]string{"dsh"}, []string{"models", "mcp"}, true)
	input.Models = syncModels(t)

	wantPaths := make([]string, 0, len(profileNames)+1)
	for _, name := range profileNames {
		wantPaths = append(wantPaths, filepath.Join(profilesRoot, name, "cordis.patch.yml"))
	}
	// The global patch is planned after the profile files in a fixed position.
	wantPaths = append(wantPaths, filepath.Join(home, ".dsh", "cordis.patch.yml"))

	firstFingerprint := ""
	for iteration := 0; iteration < 20; iteration++ {
		plan, err := Plan(cfg, input)
		if err != nil {
			t.Fatalf("Plan[%d]: %v", iteration, err)
		}
		fingerprint := plan.FileFingerprint()
		if fingerprint == "" {
			t.Fatal("empty file fingerprint")
		}
		if iteration == 0 {
			firstFingerprint = fingerprint
		} else if fingerprint != firstFingerprint {
			t.Fatalf("fingerprint changed on iteration %d: got %s want %s", iteration, fingerprint, firstFingerprint)
		}
		var gotPaths []string
		for _, target := range plan.Targets {
			if target.Tool != "dsh" {
				continue
			}
			for _, file := range target.Files {
				gotPaths = append(gotPaths, file.Path)
			}
		}
		if len(gotPaths) != len(wantPaths) {
			t.Fatalf("iteration %d DSH files = %v, want %v", iteration, gotPaths, wantPaths)
		}
		for index := range wantPaths {
			if gotPaths[index] != wantPaths[index] {
				t.Fatalf("iteration %d DSH file order = %v, want %v", iteration, gotPaths, wantPaths)
			}
		}
	}
}
