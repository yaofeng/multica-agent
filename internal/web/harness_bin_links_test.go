package web

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestSyncHarnessBinLinksConcurrent(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	cfg := env.cfg.withDefaults()
	selection := emptyHarnessSelection()
	for _, tool := range HarnessTools {
		selection.Initial[tool.ID] = "1.0.0"
		selection.Current[tool.ID] = "1.0.0"
	}

	const workers = 16
	const iterations = 20
	var wg sync.WaitGroup
	errs := make(chan error, workers*iterations)
	start := make(chan struct{})
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for j := 0; j < iterations; j++ {
				if err := syncHarnessBinLinks(cfg, selection); err != nil {
					errs <- err
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("syncHarnessBinLinks concurrent call failed: %v", err)
	}

	for _, tool := range HarnessTools {
		link := harnessLinkPath(cfg, tool.ID)
		target, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("readlink %s: %v", link, err)
		}
		wantSuffix := filepath.Join("versions", tool.ID, "1.0.0", "bin", tool.ID)
		if !strings.HasSuffix(target, wantSuffix) {
			t.Fatalf("link %s target = %q, want suffix %q", link, target, wantSuffix)
		}
	}
	leftovers, err := filepath.Glob(filepath.Join(root, "bin", "*.tmp*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(leftovers) > 0 {
		t.Fatalf("leftover temp bin links: %v", leftovers)
	}
}

func TestHarnessViewPreservesSelectionWhenBinLinkSyncFails(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "1.0.0", "codex": "1.0.0", "claude": "1.0.0"})
	cfg := env.cfg.withDefaults()
	selection := emptyHarnessSelection()
	for _, tool := range HarnessTools {
		selection.Initial[tool.ID] = "1.0.0"
		selection.Current[tool.ID] = "1.0.0"
	}
	if err := writeHarnessSelection(cfg, selection); err != nil {
		t.Fatal(err)
	}
	// A directory at the dsh link path makes os.Rename fail while the
	// selection file itself is still valid and readable.
	linkDir := harnessLinkPath(cfg, "dsh")
	if err := os.MkdirAll(linkDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linkDir, "keep"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureHarnessInitializedLocal(cfg); err == nil {
		t.Fatal("expected syncHarnessBinLinks to fail on directory link path")
	}

	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	view := srv.harnessPageViewLocal("session")
	found := false
	for _, tool := range view.Tools {
		if tool.ID != "dsh" {
			continue
		}
		found = true
		if tool.CurrentVersion != "1.0.0" || tool.InitialVersion != "1.0.0" {
			t.Fatalf("dsh view after bin link failure = %+v", tool)
		}
	}
	if !found {
		t.Fatal("dsh tool missing from view")
	}
	if entries, err := os.ReadDir(filepath.Join(root, "bin")); err == nil {
		for _, entry := range entries {
			if strings.Contains(entry.Name(), ".tmp") {
				t.Fatalf("leftover temp bin link after failure: %s", entry.Name())
			}
		}
	}
}
