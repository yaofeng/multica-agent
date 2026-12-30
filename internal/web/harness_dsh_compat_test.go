package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeDSHPluginManifest(t *testing.T, home, version, rangeExpr string) {
	t.Helper()
	path := filepath.Join(home, ".dsh", "profiles", "multica", "node_modules", "@multica-ai", "dsh-runtime", "package.json")
	payload, err := json.Marshal(map[string]any{
		"name":    harnessDSHPluginPackage,
		"version": version,
		"engines": map[string]string{"dsh": rangeExpr},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessFile(t, path, payload)
	profileManifest := filepath.Join(home, ".dsh", "profiles", "multica", "package.json")
	profilePayload, err := json.Marshal(map[string]any{
		"name":         "dsh-profile-multica",
		"private":      true,
		"dependencies": map[string]any{harnessDSHPluginPackage: version},
		"dsh": map[string]any{
			"profile": map[string]any{"bundles": []string{harnessDSHPluginPackage}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessFile(t, profileManifest, profilePayload)
}

func TestSatisfiesHarnessSemverRange(t *testing.T) {
	cases := []struct {
		version string
		rangeEx string
		want    bool
	}{
		{"0.2.2-rc.1", ">=0.2.2-rc.1 <0.3.0", true},
		{"0.2.2", ">=0.2.2-rc.1 <0.3.0", true},
		{"0.3.0-rc.5", ">=0.2.2-rc.1 <0.3.0", true},
		{"0.3.0-rc.6", ">=0.2.2-rc.1 <0.3.0", true},
		{"0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0", false},
		{"0.2.2-rc.0", ">=0.2.2-rc.1 <0.3.0", false},
		{"0.3.0", ">=0.2.2-rc.1 <0.3.0", false},
		{"0.4.1-alpha.1", ">=0.2.2-rc.1 <0.3.0", false},
		{"0.3.0-rc.5", ">=0.3.0-rc.4 <0.3.0 || >=0.4.0-rc.1 <0.5.0", true},
		{"0.4.2", ">=0.3.0-rc.4 <0.3.0 || >=0.4.0-rc.1 <0.5.0", true},
		{"0.3.0-rc.5", "^0.3.0-rc.1", true},
		{"0.4.0", "^0.3.0-rc.1", false},
		{"0.3.9", "~0.3.2", true},
		{"0.4.0", "~0.3.2", false},
		{"1.2.3", "*", true},
		{"1.2.3", "workspace:*", false},
		{"bad", ">=0.2.0", false},
		{"1.2.3", "", false},
	}
	for _, tc := range cases {
		if got := satisfiesHarnessSemverRange(tc.version, tc.rangeEx); got != tc.want {
			t.Errorf("satisfiesHarnessSemverRange(%q, %q) = %v, want %v", tc.version, tc.rangeEx, got, tc.want)
		}
	}
}

func TestDSHPluginCompatibilityFromProfileAndBundle(t *testing.T) {
	home := t.TempDir()
	cfg := Config{
		Home: home,
		Environ: func() []string {
			return []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		},
	}.withDefaults()
	writeDSHPluginManifest(t, home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")

	compatible := dshCompatibilityFor(cfg, "0.3.0-rc.5")
	if compatible == nil || !compatible.CurrentCompatible || compatible.CurrentIncompatible() {
		t.Fatalf("compatible view = %+v", compatible)
	}
	if compatible.Requirement != ">=0.2.2-rc.1 <0.3.0" || compatible.PluginVersion != "0.2.1-private.1" || compatible.Source != "profile" {
		t.Fatalf("compatible manifest fields = %+v", compatible)
	}
	incompatible := dshCompatibilityFor(cfg, "0.4.1-alpha.1")
	if incompatible == nil || incompatible.CurrentCompatible || !incompatible.CurrentIncompatible() {
		t.Fatalf("incompatible view = %+v", incompatible)
	}
	if !strings.Contains(incompatible.Message, "不兼容") || !strings.Contains(incompatible.Message, "0.4.1-alpha.1") {
		t.Fatalf("incompatible message = %q", incompatible.Message)
	}

	// Bundle fallback when the profile has no installed plugin manifest.
	bundleHome := t.TempDir()
	bundlePath := filepath.Join(bundleHome, "dsh-runtime.tgz")
	manifest := []byte(`{"name":"@multica-ai/dsh-runtime","version":"0.2.1-private.1","engines":{"dsh":">=0.2.2-rc.1 <0.3.0"}}`)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "package/package.json", Mode: 0o644, Size: int64(len(manifest))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(manifest); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundlePath, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	bundleCfg := Config{
		Home: bundleHome,
		Env: func(name string) string {
			if name == "MULTICA_DSH_PROFILE_BUNDLE" {
				return bundlePath
			}
			return ""
		},
		Environ: func() []string {
			return []string{"HOME=" + bundleHome, "PATH=/usr/bin:/bin"}
		},
	}.withDefaults()
	bundleView := dshCompatibilityFor(bundleCfg, "0.3.0-rc.5")
	if bundleView == nil || bundleView.Source != "bundle" || !bundleView.CurrentCompatible {
		t.Fatalf("bundle compatibility view = %+v", bundleView)
	}
}

func TestDSHVersionListAndToolViewCompatibility(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{
			"name":      "@deepseek-ai/dsh",
			"dist-tags": map[string]string{"latest": "0.3.0"},
			"versions": map[string]any{
				"0.2.1-private.1": map[string]any{"version": "0.2.1-private.1", "dist": map[string]any{"tarball": "https://example.invalid/old.tgz", "integrity": "sha512-AAAA"}},
				"0.3.0-rc.5":      map[string]any{"version": "0.3.0-rc.5", "dist": map[string]any{"tarball": "https://example.invalid/rc5.tgz", "integrity": "sha512-AAAA"}},
				"0.3.0-rc.6":      map[string]any{"version": "0.3.0-rc.6", "dist": map[string]any{"tarball": "https://example.invalid/rc6.tgz", "integrity": "sha512-AAAA"}},
				"0.3.0":           map[string]any{"version": "0.3.0", "dist": map[string]any{"tarball": "https://example.invalid/300.tgz", "integrity": "sha512-AAAA"}},
				"0.4.1-alpha.1":   map[string]any{"version": "0.4.1-alpha.1", "dist": map[string]any{"tarball": "https://example.invalid/041.tgz", "integrity": "sha512-AAAA"}},
			},
		}
		raw, _ := json.Marshal(payload)
		_, _ = w.Write(raw)
	}))
	defer registry.Close()
	env.cfg.HarnessRegistry = registry.URL
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	selection, err := readHarnessSelection(cfg)
	if err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")

	view := buildHarnessToolView(cfg, selection, tool)
	if view.Compatibility == nil || !view.Compatibility.CurrentCompatible || view.Compatibility.Requirement != ">=0.2.2-rc.1 <0.3.0" {
		t.Fatalf("tool view compatibility = %+v", view.Compatibility)
	}

	list, err := listHarnessVersions(context.Background(), cfg, tool, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if list.Compatibility == nil || list.Compatibility.PluginVersion != "0.2.1-private.1" {
		t.Fatalf("version list compatibility = %+v", list.Compatibility)
	}
	byVersion := map[string]HarnessVersionView{}
	for _, item := range list.Versions {
		byVersion[item.Version] = item
	}
	for _, want := range []struct {
		version    string
		compatible bool
	}{
		{"0.3.0-rc.5", true},
		{"0.3.0-rc.6", true},
		{"0.3.0", false},
		{"0.4.1-alpha.1", false},
		{"0.2.1-private.1", false},
	} {
		item, ok := byVersion[want.version]
		if !ok {
			t.Fatalf("version %s missing from list: %+v", want.version, list.Versions)
		}
		if item.Compatible == nil || *item.Compatible != want.compatible {
			t.Errorf("version %s compatible = %v, want %v", want.version, item.Compatible, want.compatible)
		}
		if !want.compatible && !strings.Contains(item.CompatibilityNote, "不兼容") {
			t.Errorf("version %s compatibility note = %q", want.version, item.CompatibilityNote)
		}
		if want.compatible && item.CompatibilityNote != "" {
			t.Errorf("compatible version %s has note %q", want.version, item.CompatibilityNote)
		}
	}

	raw, err := json.Marshal(view)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Compatibility *HarnessCompatibilityView `json:"compatibility"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Compatibility == nil || decoded.Compatibility.Requirement != ">=0.2.2-rc.1 <0.3.0" || !decoded.Compatibility.CurrentCompatible {
		t.Fatalf("tool view JSON missing compatibility: %s", raw)
	}
}

func TestApplyHarnessVersionDSHBlocksIncompatibleAndProbeFailure(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")

	// Already-installed incompatible version fails at verify without touching the current selection.
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "0.4.1-alpha.1", "bin", "dsh"), "0.4.1-alpha.1")
	probeCalls := 0
	oldProbe := runHarnessProfileProbe
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		probeCalls++
		return harnessProfileProbeResult{OK: true, PluginVersion: "0.2.1-private.1"}
	}
	defer func() { runHarnessProfileProbe = oldProbe }()

	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.4.1-alpha.1")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("incompatible switch result = %+v", res)
	}
	if !strings.Contains(res.Error, "不兼容") || !strings.Contains(res.Steps[1].Detail, ">=0.2.2-rc.1 <0.3.0") {
		t.Fatalf("incompatible switch error = %q detail = %q", res.Error, res.Steps[1].Detail)
	}
	if probeCalls != 0 {
		t.Fatalf("known incompatible version still invoked probe %d times", probeCalls)
	}
	selection, _ := readHarnessSelection(cfg)
	if selection.Current["dsh"] != "0.3.0-rc.5" {
		t.Fatalf("selection changed after blocked incompatible switch: %+v", selection)
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "0.3.0-rc.5" {
		t.Fatalf("link changed after blocked incompatible switch: %q", got)
	}

	// A compatible target still fails when the runtime profile probe fails; current version is preserved.
	writeHarnessScript(t, filepath.Join(root, "versions", "dsh", "0.3.0-rc.6", "bin", "dsh"), "0.3.0-rc.6")
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		probeCalls++
		return harnessProfileProbeResult{TimedOut: true, Detail: "Plugin @multica-ai/dsh-runtime@0.2.1-private.1 is incompatible with dsh 0.3.0-rc.6"}
	}
	res = applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.6")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("probe failure switch result = %+v", res)
	}
	if !strings.Contains(res.Error, "DSH profile 探测失败") || !strings.Contains(res.Error, "已保留当前版本 0.3.0-rc.5") {
		t.Fatalf("probe failure error = %q", res.Error)
	}
	if probeCalls != 1 {
		t.Fatalf("probe call count = %d, want 1", probeCalls)
	}
	selection, _ = readHarnessSelection(cfg)
	if selection.Current["dsh"] != "0.3.0-rc.5" {
		t.Fatalf("selection changed after probe failure: %+v", selection)
	}
	if got, _ := probeHarnessVersion(cfg, "dsh", harnessLinkPath(cfg, "dsh")); got != "0.3.0-rc.5" {
		t.Fatalf("link changed after probe failure: %q", got)
	}

	// Same-version recheck also reports probe failure instead of claiming success.
	res = applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.5")
	if res.OK || res.Steps[1].Status != harnessStepFailed || !strings.Contains(res.Error, "DSH profile 探测失败") {
		t.Fatalf("same-version probe failure result = %+v", res)
	}

	// With a passing probe the compatible switch succeeds and reports the probe detail.
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		return harnessProfileProbeResult{OK: true, PluginVersion: "0.2.1-private.1"}
	}
	res = applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.6")
	if !res.OK || res.Version != "0.3.0-rc.6" {
		t.Fatalf("compatible switch result = %+v", res)
	}
	if !strings.Contains(res.Steps[1].Detail, "DSH profile 兼容性探测通过") {
		t.Fatalf("compatible switch verify detail = %q", res.Steps[1].Detail)
	}
}

func TestApplyHarnessVersionDSHRegistryInstallProbeFailureCleansStaging(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload := map[string]any{
			"name":      "@deepseek-ai/dsh",
			"dist-tags": map[string]string{"latest": "0.3.0-rc.6"},
			"versions": map[string]any{
				"0.3.0-rc.6": map[string]any{"version": "0.3.0-rc.6", "dist": map[string]any{"tarball": "https://example.invalid/dsh.tgz", "integrity": "sha512-AAAA"}},
			},
		}
		raw, _ := json.Marshal(payload)
		_, _ = w.Write(raw)
	}))
	defer registry.Close()
	env.cfg.HarnessRegistry = registry.URL
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	oldDownload, oldInstall := harnessDownloadTarball, harnessInstallPackage
	defer func() { harnessDownloadTarball, harnessInstallPackage = oldDownload, oldInstall }()
	harnessDownloadTarball = func(ctx context.Context, cfg Config, meta *harnessNPMVersion) (string, string, error) {
		dir := t.TempDir()
		path := filepath.Join(dir, "pkg.tgz")
		if err := os.WriteFile(path, []byte("fake-tarball"), 0o600); err != nil {
			return "", "", err
		}
		return path, dir, nil
	}
	harnessInstallPackage = func(ctx context.Context, cfg Config, tool, version, tarballPath, stageDir string) error {
		writeHarnessScript(t, filepath.Join(stageDir, "bin", tool), version)
		return nil
	}
	oldProbe := runHarnessProfileProbe
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		if !strings.Contains(binPath, ".staging-") {
			t.Errorf("registry probe did not use staged binary: %q", binPath)
		}
		return harnessProfileProbeResult{Detail: "DSH profile 未返回 probe 结果"}
	}
	defer func() { runHarnessProfileProbe = oldProbe }()

	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionUpgrade, "")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("registry probe failure result = %+v", res)
	}
	selection, _ := readHarnessSelection(cfg)
	if selection.Current["dsh"] != "0.3.0-rc.5" {
		t.Fatalf("selection changed after failed registry install: %+v", selection)
	}
	if _, err := os.Stat(filepath.Join(root, "versions", "dsh", "0.3.0-rc.6")); !os.IsNotExist(err) {
		t.Fatalf("failed registry install left version dir present: %v", err)
	}
	if entries, err := filepath.Glob(filepath.Join(root, "versions", "dsh", ".staging-*")); err == nil && len(entries) != 0 {
		t.Fatalf("failed registry install left staging dirs: %v", entries)
	}
}

func TestHarnessDaemonRuntimeDSHProfileProbeRegistration(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	isolatedHome := env.cfg.Home
	env.cfg.Environ = func() []string {
		return []string{"HOME=" + isolatedHome, "PATH=/usr/bin:/bin"}
	}
	cfg := env.cfg.withDefaults()
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	selection, _ := readHarnessSelection(cfg)
	tool, _ := harnessToolByID("dsh")
	view := buildHarnessToolView(cfg, selection, tool)
	target, _ := ParseCredentialTarget("https://example.test")
	daemonEnv := daemonEnvironment(cfg, ConnectionModeInherited, target)
	status := sanitizedDaemonStatus{Agents: []string{"claude", "codex", "dsh"}}

	oldProbe := runHarnessProfileProbe
	defer func() { runHarnessProfileProbe = oldProbe }()
	probeCalled := 0
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		probeCalled++
		if environmentValue(baseEnv, "HOME") == "" {
			t.Errorf("probe base env missing HOME: %v", baseEnv)
		}
		return harnessProfileProbeResult{OK: true, PluginVersion: "0.2.1-private.1"}
	}

	healthy := buildHarnessDaemonRuntime(cfg, tool, view, selection, status, true, true, daemonEnv)
	if !healthy.Registered || !healthy.ProfileProbeChecked || !healthy.ProfileProbeOK || healthy.CompatIncompatible {
		t.Fatalf("healthy DSH runtime = %+v", healthy)
	}
	if healthy.StatusLabel() != "已发现" || healthy.StatusTone() != "ok" || healthy.ShowWarning() || healthy.NeedsRestart {
		t.Fatalf("healthy DSH labels = %+v", healthy)
	}
	if probeCalled != 1 {
		t.Fatalf("probe calls = %d, want 1", probeCalled)
	}

	// The daemon status agent list can still include dsh while the profile probe
	// fails; /api/harness must not report the runtime as registered.
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		return harnessProfileProbeResult{Detail: "Plugin @multica-ai/dsh-runtime@0.2.1-private.1 is incompatible with dsh 0.3.0-rc.5"}
	}
	failed := buildHarnessDaemonRuntime(cfg, tool, view, selection, status, true, true, daemonEnv)
	if failed.Registered || !failed.ProfileProbeChecked || failed.ProfileProbeOK || failed.CompatIncompatible {
		t.Fatalf("probe-failed DSH runtime = %+v", failed)
	}
	if failed.StatusLabel() != "profile 探测失败" || failed.StatusTone() != "warn" || !failed.ShowWarning() || !failed.NeedsRestart {
		t.Fatalf("probe-failed DSH labels = %+v", failed)
	}
	if !strings.Contains(failed.Message, "DSH profile 探测失败") || !strings.Contains(failed.Message, "daemon 未注册 DSH 运行时") {
		t.Fatalf("probe-failed message = %q", failed.Message)
	}

	// Known incompatibility is determined from the plugin engines range without
	// running a probe (a real incompatible profile probe may not terminate).
	badSelection := cloneHarnessSelection(selection)
	badSelection.Current["dsh"] = "0.4.1-alpha.1"
	writeHarnessScript(t, filepath.Join(cfg.HarnessDir, "versions", "dsh", "0.4.1-alpha.1", "bin", "dsh"), "0.4.1-alpha.1")
	if err := syncHarnessBinLinks(cfg, badSelection); err != nil {
		t.Fatal(err)
	}
	badView := buildHarnessToolView(cfg, badSelection, tool)
	if badView.Compatibility == nil || !badView.Compatibility.CurrentIncompatible() {
		t.Fatalf("bad view compatibility = %+v", badView.Compatibility)
	}
	probeCalled = 0
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		probeCalled++
		return harnessProfileProbeResult{OK: true}
	}
	incompatible := buildHarnessDaemonRuntime(cfg, tool, badView, badSelection, status, true, true, daemonEnv)
	if incompatible.Registered || !incompatible.CompatIncompatible || !incompatible.ProfileProbeChecked || incompatible.ProfileProbeOK {
		t.Fatalf("incompatible DSH runtime = %+v", incompatible)
	}
	if incompatible.StatusLabel() != "插件不兼容" || incompatible.StatusTone() != "warn" || !incompatible.ShowWarning() {
		t.Fatalf("incompatible DSH labels = %+v", incompatible)
	}
	if incompatible.NeedsRestart {
		t.Fatalf("incompatible DSH should guide version switch instead of restart: %+v", incompatible)
	}
	if probeCalled != 0 {
		t.Fatalf("incompatible DSH ran probe %d times", probeCalled)
	}
	if !strings.Contains(incompatible.Message, "不兼容") || !strings.Contains(incompatible.Message, "daemon 不会注册 DSH 运行时") {
		t.Fatalf("incompatible message = %q", incompatible.Message)
	}
	if !strings.Contains(incompatible.Hint, "切换到兼容版本") {
		t.Fatalf("incompatible hint = %q", incompatible.Hint)
	}

	// Without the daemon agent entry the existing unregistered warning remains,
	// and no profile probe is needed to know it is absent.
	if err := syncHarnessBinLinks(cfg, selection); err != nil {
		t.Fatal(err)
	}
	probeCalled = 0
	missing := buildHarnessDaemonRuntime(cfg, tool, view, selection, sanitizedDaemonStatus{Agents: []string{"claude"}}, true, true, daemonEnv)
	if missing.Registered || missing.ProfileProbeChecked || missing.StatusLabel() != "未注册为运行时" {
		t.Fatalf("unregistered DSH runtime = %+v", missing)
	}
	if probeCalled != 0 {
		t.Fatalf("unregistered DSH ran probe %d times", probeCalled)
	}
}

func TestDSHProfileProbeParserAndTimeout(t *testing.T) {
	if version, ok := parseDSHProbeOutput("dsh: warning: 1 entry did not activate\n{\"v\":1,\"type\":\"probe\",\"runtime\":\"dsh\",\"plugin_version\":\"0.2.1-private.1\",\"protocol_version\":1}\n"); !ok || version != "0.2.1-private.1" {
		t.Fatalf("parseDSHProbeOutput = %q %v", version, ok)
	}
	if _, ok := parseDSHProbeOutput("{\"v\":1,\"type\":\"other\"}"); ok {
		t.Fatal("non-probe JSON accepted")
	}
	detail := extractDSHProbeFailureDetail("dsh: skipping profile bundle \"@multica-ai/dsh-runtime\": Error: Plugin @multica-ai/dsh-runtime@0.2.1-private.1 is incompatible with dsh 0.3.0-rc.5\n", "")
	if !strings.Contains(detail, "incompatible with dsh") {
		t.Fatalf("probe failure detail = %q", detail)
	}

	home := t.TempDir()
	cfg := Config{Home: home, Environ: func() []string { return []string{"HOME=" + home, "PATH=/usr/bin:/bin"} }}.withDefaults()
	okScript := filepath.Join(home, "probe-ok.sh")
	writeHarnessScript(t, okScript, "0.3.0-rc.5")
	result := defaultHarnessProfileProbe(context.Background(), cfg, okScript, nil)
	if !result.OK || result.PluginVersion != "0.2.1-private.1" {
		t.Fatalf("default probe result = %+v", result)
	}
	hangScript := filepath.Join(home, "probe-hang.sh")
	if err := os.WriteFile(hangScript, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	started := time.Now()
	timeoutResult := defaultHarnessProfileProbe(ctx, cfg, hangScript, nil)
	if timeoutResult.OK || !timeoutResult.TimedOut {
		t.Fatalf("timeout probe result = %+v", timeoutResult)
	}
	if time.Since(started) > 3*time.Second {
		t.Fatalf("probe timeout took too long: %v", time.Since(started))
	}
	if !strings.Contains(timeoutResult.Detail, "超时") {
		t.Fatalf("timeout detail = %q", timeoutResult.Detail)
	}
}

func TestHarnessTemplateShowsDSHCompatibilityAndHidesRestartWhenIncompatible(t *testing.T) {
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	compatView := &HarnessCompatibilityView{
		Plugin: harnessDSHPluginPackage, PluginVersion: "0.2.1-private.1",
		Requirement: ">=0.2.2-rc.1 <0.3.0", Source: "profile",
		CurrentVersion: "0.4.1-alpha.1", CurrentCompatible: false,
		Message: "当前 DSH 0.4.1-alpha.1 与 Multica DSH 插件 @multica-ai/dsh-runtime@0.2.1-private.1 不兼容（插件要求 DSH 版本 >=0.2.2-rc.1 <0.3.0），daemon 不会注册 DSH 运行时。",
	}
	tool := HarnessToolView{
		ID: "dsh", Name: "DSH", Package: "@deepseek-ai/dsh",
		Executable: true, ExecutableText: "可执行",
		CLIPath: "/home/u/.local/share/multica-harness/bin/dsh", CLIDisplay: "~/.local/share/multica-harness/bin/dsh",
		TaskEntry: "/home/u/.local/share/multica-harness/bin/dsh", TaskEntryText: "~/.local/share/multica-harness/bin/dsh",
		Compatibility: compatView,
		DaemonRuntime: HarnessDaemonRuntimeView{
			DaemonRunning: true, Checked: true, Registered: false,
			Path: "/home/u/.local/share/multica-harness/bin/dsh", PathDisplay: "~/.local/share/multica-harness/bin/dsh", Version: "0.4.1-alpha.1",
			ExpectedPath: "/home/u/.local/share/multica-harness/bin/dsh", ExpectedDisplay: "~/.local/share/multica-harness/bin/dsh",
			CompatIncompatible: true, ProfileProbeChecked: true, ProfileProbeOK: false,
			NeedsRestart: false,
			Message:      "当前 DSH 0.4.1-alpha.1 与 Multica DSH 插件 @multica-ai/dsh-runtime@0.2.1-private.1 不兼容（插件要求 DSH 版本 >=0.2.2-rc.1 <0.3.0），daemon 不会注册 DSH 运行时。",
			Hint:         "请先切换到兼容版本（>=0.2.2-rc.1 <0.3.0）；切换后重启 daemon 生效。",
		},
	}
	page := executeTestPage(t, "harness", harnessPageData{
		View: HarnessPageView{Tools: []HarnessToolView{tool}}, Now: now,
	})
	assertHarnessCardHasNoPathSection(t, harnessCardMarkup(t, page, "dsh"), "dsh")
	for _, want := range []string{
		`data-harness-compat-warning="dsh"`, "与当前 Multica DSH 插件不兼容",
	} {
		if !strings.Contains(page, want) {
			t.Errorf("harness page missing %q", want)
		}
	}
	detail := harnessDetailPanel(t, page, "dsh")
	for _, want := range []string{
		"DSH 插件兼容性", `data-harness-detail-compat`, "插件不兼容",
		"daemon 不会注册 DSH 运行时", "请先切换到兼容版本",
	} {
		if !strings.Contains(detail, want) {
			t.Errorf("dsh detail drawer missing %q:\n%s", want, detail)
		}
	}
	if strings.Contains(page, `data-harness-daemon-restart="dsh"`) {
		t.Fatal("incompatible runtime should not offer daemon restart button")
	}
}
