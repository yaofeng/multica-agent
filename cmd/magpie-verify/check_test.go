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

func TestCodexHeadersAcceptMissingOrEmptyTable(t *testing.T) {
	missing := map[string]any{}
	if !codexHeadersAbsentOrEmpty(missing) {
		t.Fatal("missing http_headers key should be accepted")
	}
	empty := map[string]any{"http_headers": map[string]any{}}
	if !codexHeadersAbsentOrEmpty(empty) {
		t.Fatal("empty http_headers table should be accepted")
	}
	nonEmpty := map[string]any{"http_headers": map[string]any{"Authorization": "Bearer sk-test"}}
	if codexHeadersAbsentOrEmpty(nonEmpty) {
		t.Fatal("non-empty http_headers table must be rejected")
	}
	nonMap := map[string]any{"http_headers": "Authorization"}
	if codexHeadersAbsentOrEmpty(nonMap) {
		t.Fatal("non-table http_headers value must be rejected")
	}
}
