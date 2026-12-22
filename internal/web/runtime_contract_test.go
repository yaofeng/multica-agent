package web

import (
	"path/filepath"
	"testing"
)

func TestRuntimeContractPathsAreUnderMulticaMount(t *testing.T) {
	home := "/home/ubuntu"
	paths := RuntimeContractForHome(home)
	wantDir := filepath.Join(home, ".multica", "web-runtime")
	if paths.Dir != wantDir {
		t.Fatalf("contract dir = %q, want %q", paths.Dir, wantDir)
	}
	if paths.Marker != filepath.Join(wantDir, "takeover.json") {
		t.Fatalf("marker path = %q", paths.Marker)
	}
	if paths.Lock != filepath.Join(wantDir, "runtime.lock") {
		t.Fatalf("lock path = %q", paths.Lock)
	}
	if paths.Marker == paths.Lock {
		t.Fatal("marker and lock must be distinct files")
	}
	if RuntimeContractDirName == "profiles" {
		t.Fatal("contract directory must stay outside the CLI profile glob")
	}
	if RuntimeContractOwner != "multica-web" {
		t.Fatalf("owner = %q", RuntimeContractOwner)
	}
}
