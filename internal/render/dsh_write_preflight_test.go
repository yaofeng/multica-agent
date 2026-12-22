package render

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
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
	renderer.dshWriteGroup = func(entries []fileTransactionEntry) (bool, error) {
		return false, fmt.Errorf("cannot write %s: no space left on device", entries[0].path)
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
	for _, part := range []string{"no space left on device", "writable", "rerun", "leaving dsh profile unchanged"} {
		if !strings.Contains(lower, part) {
			t.Errorf("warning %q missing %q", warning, part)
		}
	}
	assertDSHSnapshotUnchanged(t, home, before)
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
