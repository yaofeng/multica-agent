package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSnapshotTreeReportsWalkErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := snapshotTree(missing); err == nil {
		t.Fatal("snapshotTree ignored a missing root directory")
	}
}

func TestSnapshotTreeCapturesRegularFiles(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "nested", "config.txt")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	state, err := snapshotTree(root)
	if err != nil {
		t.Fatalf("snapshotTree: %v", err)
	}
	if _, ok := state["nested/config.txt"]; !ok {
		t.Fatalf("snapshot missing file: %#v", state)
	}
}
