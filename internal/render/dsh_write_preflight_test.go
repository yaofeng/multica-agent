package render

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
)

func removeDSHGlobalFixture(t *testing.T, home string) {
	t.Helper()
	path := filepath.Join(home, ".dsh", "cordis.patch.yml")
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("fixture global patch still exists after removal: %v", err)
	}
}

func TestDSHReadOnlyTargetsEmitStructuredWriteRefusal(t *testing.T) {
	profileText := dshBaseProfileWith(`- insert:
    - id: mcp-magpie-hub
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-hub
        transport: streamable-http
        url: https://old.example/mcp/magpie/hub
`)
	baseURLLine := lineOfText(t, profileText, "baseURL: https://old.example")
	cases := []struct {
		name  string
		chmod func(t *testing.T, profilePath string)
	}{
		{
			name: "read-only file",
			chmod: func(t *testing.T, profilePath string) {
				if err := os.Chmod(profilePath, 0o444); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(profilePath, 0o644) })
			},
		},
		{
			name: "read-only directory",
			chmod: func(t *testing.T, profilePath string) {
				dir := filepath.Dir(profilePath)
				if err := os.Chmod(dir, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, profilePath, _ := setupDSHRefusalFixture(t, profileText)
			removeDSHGlobalFixture(t, home)
			tc.chmod(t, profilePath)
			before := takeSnapshot(t, filepath.Join(home, ".dsh"))
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if got := countLinesContaining(stderr, "warning"); got != 1 {
				t.Fatalf("expected exactly one structured warning, got %d: %q", got, stderr)
			}
			warning, ok := warningLineContaining(stderr, "warning")
			if !ok {
				t.Fatalf("expected structured write warning, got %q", stderr)
			}
			if !strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, baseURLLine)) {
				t.Errorf("warning %q missing file/use line %s:%d", warning, profilePath, baseURLLine)
			}
			if !strings.Contains(warning, "key [0].config.providers.magpie.baseURL:") {
				t.Errorf("warning %q missing indexed key path", warning)
			}
			lower := strings.ToLower(warning)
			for _, part := range []string{"permission denied", "writable", "rerun", "leaving dsh profile unchanged"} {
				if !strings.Contains(lower, part) {
					t.Errorf("warning %q missing %q", warning, part)
				}
			}
			assertDSHSnapshotUnchanged(t, home, before)
			if _, err := os.Lstat(filepath.Join(home, ".dsh", "cordis.patch.yml")); !os.IsNotExist(err) {
				t.Fatalf("global DSH patch was created after write preflight refusal (lstat err=%v)", err)
			}
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHReadOnlyProviderWarningUsesMagpieSubtreeLine(t *testing.T) {
	cases := []struct {
		name         string
		profileText  string
		expectedText string
	}{
		{
			name: "existing magpie after other",
			profileText: `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other:
        apiKeyEnv: OTHER_KEY
        baseURL: https://other.example
        api: openai-completions
        models:
          - id: user/other
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			expectedText: "baseURL: https://old.example",
		},
		{
			name: "new magpie after other",
			profileText: `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other:
        apiKeyEnv: OTHER_KEY
        baseURL: https://other.example
        api: openai-completions
        models:
          - id: user/other
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`,
			expectedText: "- id: llm-pi-ai",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, profilePath, _ := setupDSHRefusalFixture(t, tc.profileText)
			removeDSHGlobalFixture(t, home)
			if err := os.Chmod(profilePath, 0o444); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(profilePath, 0o644) })
			before := takeSnapshot(t, filepath.Join(home, ".dsh"))
			stderr, code := renderConfigStderr(t, testServer.URL)
			if code != 0 {
				t.Fatalf("exit code %d: %s", code, stderr)
			}
			if got := countLinesContaining(stderr, "warning"); got != 1 {
				t.Fatalf("expected exactly one structured warning, got %d: %q", got, stderr)
			}
			warning, ok := warningLineContaining(stderr, "warning")
			if !ok {
				t.Fatalf("expected structured write warning, got %q", stderr)
			}
			expectedLine := lineOfText(t, tc.profileText, tc.expectedText)
			otherLine := lineOfText(t, tc.profileText, "baseURL: https://other.example")
			if !strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, expectedLine)) {
				t.Errorf("warning %q missing expected use line %s:%d (other provider line %d)", warning, profilePath, expectedLine, otherLine)
			}
			if strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, otherLine)) {
				t.Errorf("warning %q points at other provider line %s:%d", warning, profilePath, otherLine)
			}
			if !strings.Contains(warning, "key [0].config.providers.magpie.baseURL:") {
				t.Errorf("warning %q missing indexed key path", warning)
			}
			assertDSHSnapshotUnchanged(t, home, before)
			if _, err := os.Lstat(filepath.Join(home, ".dsh", "cordis.patch.yml")); !os.IsNotExist(err) {
				t.Fatalf("global DSH patch was created after write preflight refusal (lstat err=%v)", err)
			}
			assertOtherToolsRendered(t, home)
		})
	}
}

func TestDSHReadOnlyDefaultWarningUsesConfigModelLine(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	initial := `# profile comment
- id: llm-pi-ai
  name: "@deepseek-ai/dsh-llm-pi-ai"
  config:
    providers:
      other:
        baseURL: https://other.example
      magpie:
        apiKeyEnv: OLD_MAGPIE_KEY
        baseURL: https://old.example
        api: openai-completions
        models:
          - id: user/keep
- id: agent-default-model
  config:
    provider: magpie
    model: old-default
`
	if err := os.WriteFile(profilePath, []byte(initial), 0o644); err != nil {
		t.Fatal(err)
	}
	if stderr, code := renderConfigStderr(t, testServer.URL); code != 0 {
		t.Fatalf("initial exit code %d: %s", code, stderr)
	}
	rendered := readFile(t, profilePath)
	needle := "  config:\n    provider: magpie\n    model: " + testDefault + "\n"
	if !strings.Contains(rendered, needle) {
		t.Fatalf("rendered profile does not contain expected default config:\n%s", rendered)
	}
	modified := strings.Replace(rendered, needle, "  config:\n    provider: magpie\n    custom:\n      model: fake\n    model: old-default\n", 1)
	if err := os.WriteFile(profilePath, []byte(modified), 0o644); err != nil {
		t.Fatal(err)
	}
	removeDSHGlobalFixture(t, home)
	if err := os.Chmod(profilePath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(profilePath, 0o644) })
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if got := countLinesContaining(stderr, "warning"); got != 1 {
		t.Fatalf("expected exactly one structured warning, got %d: %q", got, stderr)
	}
	warning, ok := warningLineContaining(stderr, "warning")
	if !ok {
		t.Fatalf("expected structured write warning, got %q", stderr)
	}
	expectedLine := lineOfText(t, modified, "    model: old-default")
	fakeLine := lineOfText(t, modified, "      model: fake")
	if !strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, expectedLine)) {
		t.Errorf("warning %q missing expected use line %s:%d (nested model line %d)", warning, profilePath, expectedLine, fakeLine)
	}
	if strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, fakeLine)) {
		t.Errorf("warning %q points at nested model line %s:%d", warning, profilePath, fakeLine)
	}
	if !strings.Contains(warning, "key [1].config.model:") {
		t.Errorf("warning %q missing indexed key path", warning)
	}
	assertDSHSnapshotUnchanged(t, home, before)
	if _, err := os.Lstat(filepath.Join(home, ".dsh", "cordis.patch.yml")); !os.IsNotExist(err) {
		t.Fatalf("global DSH patch was created after write preflight refusal (lstat err=%v)", err)
	}
	assertOtherToolsRendered(t, home)
}

func TestDSHReadOnlyMCPWarningUsesDirectConfigURLLine(t *testing.T) {
	home := setupTest(t)
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	globalText := `# global MCP profile comment
- insert:
    - id: mcp-magpie-web-search
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: magpie-web-search
        custom:
          url: https://custom.example/keep
        transport: streamable-http
        url: https://old.example/mcp/magpie/web-search
`
	if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(globalPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(globalPath, 0o644) })
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if got := countLinesContaining(stderr, "warning"); got != 1 {
		t.Fatalf("expected exactly one structured warning, got %d: %q", got, stderr)
	}
	warning, ok := warningLineContaining(stderr, "warning")
	if !ok {
		t.Fatalf("expected structured write warning, got %q", stderr)
	}
	directURLLine := lineOfText(t, globalText, "        url: https://old.example/mcp/magpie/web-search")
	customURLLine := lineOfText(t, globalText, "          url: https://custom.example/keep")
	if !strings.Contains(warning, fmt.Sprintf("%s:%d:", globalPath, directURLLine)) {
		t.Errorf("warning %q missing direct config.url line %s:%d (custom url line %d)", warning, globalPath, directURLLine, customURLLine)
	}
	if strings.Contains(warning, fmt.Sprintf("%s:%d:", globalPath, customURLLine)) {
		t.Errorf("warning %q points at custom.url line %s:%d", warning, globalPath, customURLLine)
	}
	if !strings.Contains(warning, "key insert[id=mcp-magpie-web-search].config.url:") {
		t.Errorf("warning %q missing indexed key path", warning)
	}
	lower := strings.ToLower(warning)
	for _, part := range []string{"permission denied", "writable", "rerun", "leaving dsh profile unchanged"} {
		if !strings.Contains(lower, part) {
			t.Errorf("warning %q missing %q", warning, part)
		}
	}
	assertDSHSnapshotUnchanged(t, home, before)
	assertOtherToolsRendered(t, home)
}

func TestDSHReadOnlyMissingMCPWarningUsesInsertedItemLine(t *testing.T) {
	home := setupTest(t)
	globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
	globalText := `# note id: mcp-magpie-web-search
- insert:
    - id: mcp-user
      name: '@deepseek-ai/dsh-mcp-client'
      config:
        serverName: user-mcp
        transport: streamable-http
        url: https://user.example/mcp
`
	if err := os.WriteFile(globalPath, []byte(globalText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(globalPath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(globalPath, 0o644) })
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if got := countLinesContaining(stderr, "warning"); got != 1 {
		t.Fatalf("expected exactly one structured warning, got %d: %q", got, stderr)
	}
	warning, ok := warningLineContaining(stderr, "warning")
	if !ok {
		t.Fatalf("expected structured write warning, got %q", stderr)
	}
	insertedLine := strings.Count(globalText, "\n") + 1
	if !strings.Contains(warning, fmt.Sprintf("%s:%d:", globalPath, insertedLine)) {
		t.Errorf("warning %q missing inserted item line %s:%d", warning, globalPath, insertedLine)
	}
	if strings.Contains(warning, fmt.Sprintf("%s:1:", globalPath)) {
		t.Errorf("warning %q points at comment line %s:1", warning, globalPath)
	}
	if !strings.Contains(warning, "key insert[id=mcp-magpie-web-search]:") {
		t.Errorf("warning %q missing indexed key path", warning)
	}
	assertDSHSnapshotUnchanged(t, home, before)
	assertOtherToolsRendered(t, home)
}

func TestDSHReadOnlyCreatedEntryWarningUsesAppendedLine(t *testing.T) {
	home := setupTest(t)
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	profileText := `# ordinary holder with a block scalar resembling a managed entry
- id: holder
  note: |
    - id: llm-pi-ai
- id: agent-default-model
  config:
    provider: other
    model: keep-other
`
	if err := os.WriteFile(profilePath, []byte(profileText), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profilePath, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(profilePath, 0o644) })
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("exit code %d: %s", code, stderr)
	}
	if got := countLinesContaining(stderr, "warning"); got != 1 {
		t.Fatalf("expected exactly one structured warning, got %d: %q", got, stderr)
	}
	warning, ok := warningLineContaining(stderr, "warning")
	if !ok {
		t.Fatalf("expected structured write warning, got %q", stderr)
	}
	fakeLine := lineOfText(t, profileText, "    - id: llm-pi-ai")
	expectedLine := strings.Count(profileText, "\n") + 2
	if !strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, expectedLine)) {
		t.Errorf("warning %q missing appended entry line %s:%d (block scalar line %d)", warning, profilePath, expectedLine, fakeLine)
	}
	if strings.Contains(warning, fmt.Sprintf("%s:%d:", profilePath, fakeLine)) {
		t.Errorf("warning %q points at block scalar line %s:%d", warning, profilePath, fakeLine)
	}
	if !strings.Contains(warning, "key [2].config.providers.magpie.baseURL:") {
		t.Errorf("warning %q missing indexed key path", warning)
	}
	assertDSHSnapshotUnchanged(t, home, before)
	assertOtherToolsRendered(t, home)
}

func TestDSHReadOnlyUpToDateProfileIsSkippedWithoutWarning(t *testing.T) {
	home := setupTest(t)
	if _, code := renderConfigStderr(t, testServer.URL); code != 0 {
		t.Fatalf("initial render exit code %d", code)
	}
	profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
	profileDir := filepath.Dir(profilePath)
	if err := os.Chmod(profilePath, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(profileDir, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(profileDir, 0o755)
		_ = os.Chmod(profilePath, 0o644)
	})
	before := takeSnapshot(t, home)
	stderr, code := renderConfigStderr(t, testServer.URL)
	if code != 0 {
		t.Fatalf("second exit code %d: %s", code, stderr)
	}
	if strings.Contains(strings.ToLower(stderr), "warning") {
		t.Fatalf("up-to-date read-only profile produced warning: %s", stderr)
	}
	after := takeSnapshot(t, home)
	if !snapshotsEqual(before, after) {
		t.Fatalf("render changed files despite up-to-date read-only profile")
	}
}

func TestDSHPostPreflightWriteFailureUsesStructuredWarning(t *testing.T) {
	home := setupTest(t)
	removeDSHGlobalFixture(t, home)
	t.Setenv("MAGPIE_BASE_URL", testServer.URL)
	cfg := LoadConfig()
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	renderer := NewRenderer(cfg)
	renderer.fileRename = func(oldName, newName string) error {
		return fmt.Errorf("rename %s: %w", newName, syscall.ENOSPC)
	}
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	changed, err := renderer.renderDSH()
	if err != nil {
		t.Fatalf("renderDSH error: %v", err)
	}
	if changed {
		t.Fatal("renderDSH reported changes after injected write failure")
	}
	text := stderr.String()
	if got := countLinesContaining(text, "warning"); got != 1 {
		t.Fatalf("expected exactly one structured warning, got %d: %q", got, text)
	}
	warning, ok := warningLineContaining(text, "warning")
	if !ok {
		t.Fatalf("expected structured write warning, got %q", text)
	}
	path := filepath.Join(home, ".dsh", "cordis.patch.yml")
	if !regexp.MustCompile(regexp.QuoteMeta(path) + `:[1-9][0-9]*:`).MatchString(warning) {
		t.Errorf("warning %q missing failed file and use line %q", warning, path)
	}
	if !strings.Contains(warning, "key insert[id=mcp-magpie-web-search]:") {
		t.Errorf("warning %q missing indexed key path", warning)
	}
	lower := strings.ToLower(warning)
	for _, part := range []string{"no space left on device", "free disk space", "rerun", "leaving dsh profile unchanged"} {
		if !strings.Contains(lower, part) {
			t.Errorf("warning %q missing %q", warning, part)
		}
	}
	if strings.Contains(lower, "writable") {
		t.Errorf("disk-full warning %q should suggest freeing disk space instead of writability", warning)
	}
	assertDSHSnapshotUnchanged(t, home, before)
}

func TestDSHWriteFailureReportsFailedTargetAndRollback(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T, profilePath, globalPath string) func(oldName, newName string) error
	}{
		{
			name: "rollback succeeds after second write fails",
			setup: func(t *testing.T, profilePath, globalPath string) func(oldName, newName string) error {
				return func(oldName, newName string) error {
					if filepath.Clean(newName) == filepath.Clean(profilePath) {
						return fmt.Errorf("injected rename failure")
					}
					return os.Rename(oldName, newName)
				}
			},
		},
		{
			name: "rollback failure after second write fails",
			setup: func(t *testing.T, profilePath, globalPath string) func(oldName, newName string) error {
				return func(oldName, newName string) error {
					cleanNew := filepath.Clean(newName)
					if cleanNew == filepath.Clean(profilePath) {
						return fmt.Errorf("injected rename failure")
					}
					if cleanNew == filepath.Clean(globalPath) && strings.Contains(filepath.Base(oldName), ".rollback.") {
						return fmt.Errorf("injected rollback rename failure")
					}
					return os.Rename(oldName, newName)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := setupTest(t)
			globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
			profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
			globalBefore := readFile(t, globalPath)
			profileBefore := readFile(t, profilePath)
			profileLine := lineOfText(t, profileBefore, "baseURL: https://old.example")
			t.Setenv("MAGPIE_BASE_URL", testServer.URL)
			cfg := LoadConfig()
			var stdout, stderr bytes.Buffer
			cfg.Stdout = &stdout
			cfg.Stderr = &stderr
			renderer := NewRenderer(cfg)
			renderer.fileRename = tc.setup(t, profilePath, globalPath)
			changed, err := renderer.renderDSH()
			if err != nil {
				t.Fatalf("renderDSH error: %v", err)
			}
			if changed {
				t.Fatal("renderDSH reported changes after injected write failure")
			}
			text := stderr.String()
			if got := countLinesContaining(text, "warning"); got != 1 {
				t.Fatalf("expected exactly one structured warning, got %d: %q", got, text)
			}
			warning, ok := warningLineContaining(text, "warning")
			if !ok {
				t.Fatalf("expected structured write warning, got %q", text)
			}
			if !strings.Contains(warning, fmt.Sprintf("refusing %s:%d:", profilePath, profileLine)) {
				t.Errorf("warning %q does not point at failed profile %s:%d", warning, profilePath, profileLine)
			}
			if !strings.Contains(warning, "key [0].config.providers.magpie.baseURL:") {
				t.Errorf("warning %q missing failed key path", warning)
			}
			lower := strings.ToLower(warning)
			if !strings.Contains(lower, "injected rename failure") {
				t.Errorf("warning %q missing original system error", warning)
			}
			if strings.Contains(lower, "leaving dsh profile unchanged") {
				t.Errorf("warning %q incorrectly ends with unchanged suffix", warning)
			}
			if got := readFile(t, profilePath); got != profileBefore {
				t.Fatalf("failed profile target changed:\n%s", got)
			}
			if tc.name == "rollback succeeds after second write fails" {
				for _, part := range []string{"rolled back", "content restored", "mtime not restored"} {
					if !strings.Contains(lower, part) {
						t.Errorf("warning %q missing rollback detail %q", warning, part)
					}
				}
				if got := readFile(t, globalPath); got != globalBefore {
					t.Fatalf("rolled back global patch content changed:\n%s", got)
				}
			} else {
				for _, part := range []string{"rollback", "rollback failed", "not restored", "injected rollback rename failure", globalPath} {
					if !strings.Contains(lower, strings.ToLower(part)) {
						t.Errorf("warning %q missing rollback failure detail %q", warning, part)
					}
				}
				if got := readFile(t, globalPath); got == globalBefore {
					t.Fatal("global patch should remain changed after rollback failure")
				}
			}
		})
	}
}

func snapshotsEqual(first, second map[string]snapshotEntry) bool {
	if len(first) != len(second) {
		return false
	}
	for key, entry := range first {
		if second[key] != entry {
			return false
		}
	}
	return true
}

func TestDSHWriteFailureDiskFullUsesENOSPCErrorNotPathText(t *testing.T) {
	home := setupTest(t)
	removeDSHGlobalFixture(t, home)
	t.Setenv("MAGPIE_BASE_URL", testServer.URL)
	cfg := LoadConfig()
	var stdout, stderr bytes.Buffer
	cfg.Stdout = &stdout
	cfg.Stderr = &stderr
	renderer := NewRenderer(cfg)
	renderer.fileRename = func(oldName, newName string) error {
		return &os.PathError{
			Op:   "rename",
			Path: filepath.Join("/tmp", "enospc-not-disk-full", filepath.Base(newName)),
			Err:  syscall.EACCES,
		}
	}
	before := takeSnapshot(t, filepath.Join(home, ".dsh"))
	changed, err := renderer.renderDSH()
	if err != nil {
		t.Fatalf("renderDSH error: %v", err)
	}
	if changed {
		t.Fatal("renderDSH reported changes after injected write failure")
	}
	text := stderr.String()
	if got := countLinesContaining(text, "warning"); got != 1 {
		t.Fatalf("expected exactly one structured warning, got %d: %q", got, text)
	}
	warning, ok := warningLineContaining(text, "warning")
	if !ok {
		t.Fatalf("expected structured write warning, got %q", text)
	}
	lower := strings.ToLower(warning)
	for _, part := range []string{"permission denied", "writable", "rerun", "leaving dsh profile unchanged"} {
		if !strings.Contains(lower, part) {
			t.Errorf("warning %q missing %q", warning, part)
		}
	}
	if strings.Contains(lower, "free disk space") {
		t.Errorf("permission warning with enospc in path %q should not suggest freeing disk space", warning)
	}
	assertDSHSnapshotUnchanged(t, home, before)
}
