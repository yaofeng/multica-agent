package render

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSymlinkRefusalLeavesLinkAndTargetUnchanged(t *testing.T) {
	oldTime := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	cases := []struct {
		name       string
		target     string
		relLink    string
		victimName string
		content    string
	}{
		{name: "codex config", target: "codex", relLink: filepath.Join(".codex", "config.toml"), victimName: "codex-config.toml", content: "model = \"original\"\n"},
		{name: "claude settings", target: "claude", relLink: filepath.Join(".claude", "settings.json"), victimName: "claude-settings.json", content: "{\"mcpServers\":{\"keep\":{\"command\":\"keep\"}}}\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTest(t)
			cfg := syncPlanConfig(t, home)
			victimDir := filepath.Join(t.TempDir(), "outside")
			if err := os.MkdirAll(victimDir, 0o755); err != nil {
				t.Fatal(err)
			}
			victim := filepath.Join(victimDir, tc.victimName)
			if err := os.WriteFile(victim, []byte(tc.content), 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(victim, 0o640); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(victim, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(home, tc.relLink)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(link)
			if err := os.Symlink(victim, link); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			if err := os.Chtimes(victim, oldTime, oldTime); err != nil {
				t.Fatal(err)
			}
			linkInfoBefore, err := os.Lstat(link)
			if err != nil {
				t.Fatal(err)
			}
			linkTargetBefore, err := os.Readlink(link)
			if err != nil {
				t.Fatal(err)
			}
			assertUnchanged := func(phase string) {
				t.Helper()
				linkInfo, err := os.Lstat(link)
				if err != nil {
					t.Fatalf("%s: lstat link: %v", phase, err)
				}
				if linkInfo.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("%s: symlink was replaced", phase)
				}
				linkTarget, err := os.Readlink(link)
				if err != nil || linkTarget != linkTargetBefore {
					t.Fatalf("%s: symlink target changed %q -> %q (%v)", phase, linkTargetBefore, linkTarget, err)
				}
				if !linkInfo.ModTime().Equal(linkInfoBefore.ModTime()) {
					t.Fatalf("%s: symlink mtime changed %v -> %v", phase, linkInfoBefore.ModTime(), linkInfo.ModTime())
				}
				if linkInfo.Mode().Perm() != linkInfoBefore.Mode().Perm() {
					t.Fatalf("%s: symlink mode changed %v -> %v", phase, linkInfoBefore.Mode().Perm(), linkInfo.Mode().Perm())
				}
				victimInfo, err := os.Lstat(victim)
				if err != nil {
					t.Fatalf("%s: lstat victim: %v", phase, err)
				}
				if victimInfo.Mode().Perm() != 0o640 {
					t.Fatalf("%s: victim mode changed to %v", phase, victimInfo.Mode().Perm())
				}
				if !victimInfo.ModTime().Equal(oldTime) {
					t.Fatalf("%s: victim mtime changed %v -> %v", phase, oldTime, victimInfo.ModTime())
				}
				got, err := os.ReadFile(victim)
				if err != nil {
					t.Fatalf("%s: read victim: %v", phase, err)
				}
				if string(got) != tc.content {
					t.Fatalf("%s: victim content changed:\n%s", phase, got)
				}
			}

			input := syncInput([]string{tc.target}, []string{"models", "mcp"}, false)
			input.Models = syncModels(t)
			plan, err := Plan(cfg, input)
			if err != nil {
				t.Fatalf("Plan: %v", err)
			}
			assertUnchanged("after Plan")
			blocked := false
			refusedPath := false
			for _, target := range plan.Targets {
				if !target.Blocked {
					continue
				}
				blocked = true
				for _, refusal := range target.Refusals {
					if refusal.Class == RefusalPath {
						refusedPath = true
					}
				}
				if RefusalClass(target.BlockedClass) == RefusalPath {
					refusedPath = true
				}
			}
			if !blocked || !refusedPath {
				t.Fatalf("Plan did not refuse symlink with RefusalPath: %+v", plan.Targets)
			}
			result := Apply(cfg, plan, ApplyOptions{})
			assertUnchanged("after Apply")
			blocked = false
			refusedPath = false
			for _, target := range result.Targets {
				if target.Status == "blocked" {
					blocked = true
					if target.Class == RefusalPath {
						refusedPath = true
					}
				}
			}
			if !blocked || !refusedPath {
				t.Fatalf("Apply did not report RefusalPath block: %+v", result.Targets)
			}
		})
	}
}
