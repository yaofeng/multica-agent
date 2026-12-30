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
)

func writeDSHTestBundle(t *testing.T, path, name, version, rangeExpr string) {
	t.Helper()
	manifest, err := json.Marshal(map[string]any{
		"name":    name,
		"version": version,
		"engines": map[string]string{"dsh": rangeExpr},
	})
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeTestPnpmInHarnessPATH(t *testing.T, home string) {
	t.Helper()
	path := filepath.Join(home, ".local", "bin", "pnpm")
	writeHarnessFile(t, path, []byte("#!/bin/sh\necho 10.0.0\nexit 0\n"))
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func dshProfileTestConfig(env *testEnv, dshHome, bundle string) Config {
	cfg := env.cfg
	home := env.cfg.Home
	cfg.Env = func(name string) string {
		switch name {
		case "DSH_HOME":
			return dshHome
		case harnessDSHProfileBundleEnv:
			return bundle
		}
		return ""
	}
	cfg.Environ = func() []string {
		entries := []string{"HOME=" + home, "PATH=/usr/bin:/bin"}
		if dshHome != "" {
			entries = append(entries, "DSH_HOME="+dshHome)
		}
		if bundle != "" {
			entries = append(entries, harnessDSHProfileBundleEnv+"="+bundle)
		}
		return entries
	}
	return cfg.withDefaults()
}

func TestDSHProfileValidationStates(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	cfg := dshProfileTestConfig(env, "", "")
	profileDir := filepath.Join(home, ".dsh", "profiles", "multica")
	// A directory that only holds the synced cordis.patch.yml is still missing a profile.
	writeHarnessFile(t, filepath.Join(profileDir, "cordis.patch.yml"), []byte("- id: llm-pi-ai\n"))
	if status := inspectDSHProfile(cfg, nil); status.State != dshProfileStateMissing {
		t.Fatalf("cordis-only profile = %+v, want missing", status)
	}

	// dependencies alone do not load the runtime bundle.
	writeHarnessFile(t, filepath.Join(profileDir, "package.json"), []byte(`{"name":"p","dependencies":{"@multica-ai/dsh-runtime":"0.2.1-private.1"}}`))
	if status := inspectDSHProfile(cfg, nil); status.State != dshProfileStateInvalid {
		t.Fatalf("dependencies-only profile = %+v, want invalid", status)
	}

	// The old bundle package requires an explicit manual migration.
	writeHarnessFile(t, filepath.Join(profileDir, "package.json"), []byte(`{"name":"p","dsh":{"profile":{"bundles":["dsh-profile-multica"]}}}`))
	if status := inspectDSHProfile(cfg, nil); status.State != dshProfileStateLegacy {
		t.Fatalf("legacy profile = %+v, want legacy", status)
	}

	// Declared bundle without an installed runtime still counts as missing runtime.
	writeHarnessFile(t, filepath.Join(profileDir, "package.json"), []byte(`{"name":"p","dsh":{"profile":{"bundles":["@multica-ai/dsh-runtime"]}}}`))
	if status := inspectDSHProfile(cfg, nil); status.State != dshProfileStateRuntimeMissing {
		t.Fatalf("profile without runtime = %+v, want runtime_missing", status)
	}

	writeDSHPluginManifest(t, home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	if status := inspectDSHProfile(cfg, nil); status.State != dshProfileStateOK {
		t.Fatalf("valid profile = %+v, want ok", status)
	}
}

func TestApplyHarnessVersionDSHMissingProfileGivesGuidance(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	cfg := dshProfileTestConfig(env, "", "")
	// Reproduce the standalone host state: config sync wrote cordis.patch.yml,
	// but there is no profile package.json / bundle.
	writeHarnessFile(t, filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml"), []byte("- id: llm-pi-ai\n"))
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	oldProbe := runHarnessProfileProbe
	probeCalls := 0
	runHarnessProfileProbe = func(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
		probeCalls++
		return harnessProfileProbeResult{OK: true, PluginVersion: "0.2.1-private.1"}
	}
	defer func() { runHarnessProfileProbe = oldProbe }()

	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.5")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("missing profile switch result = %+v", res)
	}
	for _, want := range []string{"缺少 DSH profile", harnessDSHPluginPackage, harnessDSHProfileBundleEnv} {
		if !strings.Contains(res.Error, want) {
			t.Fatalf("missing profile error %q missing %q", res.Error, want)
		}
	}
	for _, forbidden := range []string{"DSH profile 探测失败", "index.js", "at loadProfile"} {
		if strings.Contains(res.Error, forbidden) {
			t.Fatalf("missing profile error leaked probe/stack detail %q: %s", forbidden, res.Error)
		}
	}
	if probeCalls != 0 {
		t.Fatalf("probe ran %d times without a valid profile", probeCalls)
	}
	selection, _ := readHarnessSelection(cfg)
	if selection.Current["dsh"] != "0.3.0-rc.5" {
		t.Fatalf("selection changed after missing profile failure: %+v", selection)
	}
}

func TestApplyHarnessVersionDSHNPMInstallFailureIsDistinct(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	cfg := dshProfileTestConfig(env, "", "")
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
	cfg.HarnessRegistry = registry.URL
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
		return os.ErrClosed
	}
	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.6")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("npm failure result = %+v", res)
	}
	if !strings.Contains(res.Error, "安装版本失败") || strings.Contains(res.Error, "缺少 DSH profile") {
		t.Fatalf("npm failure error = %q, want install failure distinct from profile guidance", res.Error)
	}
	if entries, err := filepath.Glob(filepath.Join(root, "versions", "dsh", ".staging-*")); err == nil && len(entries) != 0 {
		t.Fatalf("failed npm install left staging dirs: %v", entries)
	}
}

func TestDefaultDSHProfileBundleInstallGeneratesBundleManifest(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	bundlePath := filepath.Join(home, "bundles", "dsh-runtime.tgz")
	writeDSHTestBundle(t, bundlePath, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := dshProfileTestConfig(env, dshHome, bundlePath)
	// The probe requires a working pnpm --version, not merely a LookPath hit.
	pnpmPath := filepath.Join(home, ".local", "bin", "pnpm")
	writeHarnessFile(t, pnpmPath, []byte("#!/bin/sh\necho 10.0.0\nexit 0\n"))
	if err := os.Chmod(pnpmPath, 0o755); err != nil {
		t.Fatal(err)
	}

	// Fake dsh: `plugin --profile multica add` installs the runtime and writes a
	// package.json with only a dependencies entry (no dsh.profile.bundles).
	script := filepath.Join(home, "fake-dsh")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"--profile\" ] && [ \"$3\" = \"multica\" ] && [ \"$4\" = \"add\" ]; then\n" +
		"  mkdir -p \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime\"\n" +
		"  printf '%s' '{\"name\":\"@multica-ai/dsh-runtime\",\"version\":\"0.2.1-private.1\",\"engines\":{\"dsh\":\">=0.2.2-rc.1 <0.3.0\"}}' > \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime/package.json\"\n" +
		"  printf '%s' '{\"name\":\"dsh-profile-multica\",\"dependencies\":{\"@multica-ai/dsh-runtime\":\"0.2.1-private.1\"}}' > \"$DSH_HOME/profiles/multica/package.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"echo unexpected >&2\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := defaultDSHProfileBundleInstall(context.Background(), cfg, script, bundlePath, nil); err != nil {
		t.Fatalf("defaultDSHProfileBundleInstall: %v", err)
	}
	manifestPath := filepath.Join(dshHome, "profiles", "multica", "package.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	bundles := parseDSHProfileBundles(doc)
	if len(bundles) != 1 || bundles[0] != harnessDSHPluginPackage {
		t.Fatalf("generated profile bundles = %v (manifest=%s)", bundles, raw)
	}
	if status := inspectDSHProfile(cfg, nil); !status.OK() {
		t.Fatalf("profile after install = %+v", status)
	}
}

func TestApplyHarnessVersionDSHAutoInstallsConfiguredBundle(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	bundlePath := filepath.Join(home, "bundles", "dsh-runtime.tgz")
	writeDSHTestBundle(t, bundlePath, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := dshProfileTestConfig(env, dshHome, bundlePath)
	writeTestPnpmInHarnessPATH(t, home)
	// Only cordis.patch.yml exists before the switch.
	writeHarnessFile(t, filepath.Join(dshHome, "profiles", "multica", "cordis.patch.yml"), []byte("- id: llm-pi-ai\n"))
	// Make the installed DSH binary handle both --probe and plugin add.
	dshBin := filepath.Join(root, "versions", "dsh", "0.3.0-rc.5", "bin", "dsh")
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"echo 0.3.0-rc.5\n" +
		"if [ \"$1\" = \"--profile\" ] && [ \"$2\" = \"multica\" ] && [ \"$3\" = \"--probe\" ]; then\n" +
		"  echo '{\"v\":1,\"type\":\"probe\",\"runtime\":\"dsh\",\"plugin_version\":\"0.2.1-private.1\",\"protocol_version\":1}'\n" +
		"  exit 0\n" +
		"fi\n" +
		"if [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"--profile\" ] && [ \"$3\" = \"multica\" ] && [ \"$4\" = \"add\" ]; then\n" +
		"  mkdir -p \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime\"\n" +
		"  printf '%s' '{\"name\":\"@multica-ai/dsh-runtime\",\"version\":\"0.2.1-private.1\",\"engines\":{\"dsh\":\">=0.2.2-rc.1 <0.3.0\"}}' > \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime/package.json\"\n" +
		"  printf '%s' '{\"name\":\"dsh-profile-multica\",\"dependencies\":{\"@multica-ai/dsh-runtime\":\"0.2.1-private.1\"}}' > \"$DSH_HOME/profiles/multica/package.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(dshBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.5")
	if !res.OK {
		t.Fatalf("auto-install bundle switch result = %+v", res)
	}
	if !strings.Contains(res.Steps[1].Detail, "已自动安装 DSH profile bundle") || !strings.Contains(res.Steps[1].Detail, "兼容性探测通过") {
		t.Fatalf("verify detail = %q", res.Steps[1].Detail)
	}
	raw, err := os.ReadFile(filepath.Join(dshHome, "profiles", "multica", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	bundles := parseDSHProfileBundles(doc)
	if len(bundles) != 1 || bundles[0] != harnessDSHPluginPackage {
		t.Fatalf("auto-installed profile bundles = %v (manifest=%s)", bundles, raw)
	}
}

func TestApplyHarnessVersionDSHInvalidBundleReportsFailure(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	missingBundle := filepath.Join(home, "bundles", "missing.tgz")
	cfg := dshProfileTestConfig(env, filepath.Join(home, ".dsh"), missingBundle)
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.3.0-rc.5")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("invalid bundle result = %+v", res)
	}
	if !strings.Contains(res.Error, "缺少 DSH profile") || !strings.Contains(res.Error, "DSH runtime bundle 无效") {
		t.Fatalf("invalid bundle error = %q", res.Error)
	}
}

func TestDefaultDSHProfileBundleInstallPrechecksPnpmInHarnessPATH(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.2.2-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	bundlePath := filepath.Join(home, "bundles", "dsh-runtime.tgz")
	writeDSHTestBundle(t, bundlePath, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := dshProfileTestConfig(env, dshHome, bundlePath)
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// The install environment PATH is empty; the shared Harness PATH adds
	// ~/.local/bin, which is checked below. Keep npm offline so automatic
	// repair cannot fetch pnpm from a registry on a networked test host.
	cfg.Environ = func() []string {
		return []string{
			"HOME=" + home,
			"PATH=" + emptyBin,
			"DSH_HOME=" + dshHome,
			"NPM_CONFIG_OFFLINE=true",
			harnessDSHProfileBundleEnv + "=" + bundlePath,
		}
	}
	cfg.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	marker := filepath.Join(dshHome, "dsh-plugin-ran")
	script := filepath.Join(env.dir, "fake-dsh")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"plugin\" ]; then\n" +
		"  mkdir -p \"$DSH_HOME\"\n" +
		"  printf ran > \"$DSH_HOME/dsh-plugin-ran\"\n" +
		"  echo \"dsh: initialized profile multica at $DSH_HOME/profiles/multica\"\n" +
		"  echo \"spawn pnpm ENOENT\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	// No pnpm anywhere: fail before running dsh, with actionable guidance and no
	// raw dsh/pnpm output.
	err := defaultDSHProfileBundleInstall(context.Background(), cfg, script, bundlePath, nil)
	if err == nil {
		t.Fatal("expected missing pnpm error")
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatalf("dsh plugin ran despite missing pnpm precheck (stat err=%v)", statErr)
	}
	msg := err.Error()
	for _, want := range []string{
		"pnpm",
		"npm install -g pnpm",
		"command -v pnpm",
		"~/.config/multica-web/env",
		"PATH=/path/to/bin:/usr/local/bin:/usr/bin:/bin",
		"systemctl --user restart multica-web.service",
		"~/.dsh/profiles/multica/.plugin-manager/logs/pnpm.log",
	} {
		if !strings.Contains(msg, want) {
			t.Fatalf("missing pnpm guidance %q in %q", want, msg)
		}
	}
	for _, forbidden := range []string{"spawn pnpm ENOENT", "initialized profile", "dsh plugin --profile"} {
		if strings.Contains(msg, forbidden) {
			t.Fatalf("missing pnpm guidance leaked dsh output %q: %q", forbidden, msg)
		}
	}
	if len(msg) > 400 {
		t.Fatalf("missing pnpm guidance too long (%d bytes): %q", len(msg), msg)
	}

	// A pnpm executable under the Harness PATH (~/.local/bin) satisfies the
	// precheck and lets the fake dsh plugin install the profile.
	pnpmPath := filepath.Join(home, ".local", "bin", "pnpm")
	writeHarnessFile(t, pnpmPath, []byte("#!/bin/sh\necho 10.0.0\nexit 0\n"))
	if err := os.Chmod(pnpmPath, 0o755); err != nil {
		t.Fatal(err)
	}
	scriptBody := "#!/bin/sh\n" +
		"if [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"--profile\" ] && [ \"$3\" = \"multica\" ] && [ \"$4\" = \"add\" ]; then\n" +
		"  [ -f \"$5\" ] || exit 2\n" +
		"  mkdir -p \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime\"\n" +
		"  printf '%s' '{\"name\":\"@multica-ai/dsh-runtime\",\"version\":\"0.2.1-private.1\",\"engines\":{\"dsh\":\">=0.2.2-rc.1 <0.3.0\"}}' > \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime/package.json\"\n" +
		"  printf '%s' '{\"name\":\"dsh-profile-multica\",\"dsh\":{\"profile\":{\"bundles\":[\"@multica-ai/dsh-runtime\"]}}}' > \"$DSH_HOME/profiles/multica/package.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := defaultDSHProfileBundleInstall(context.Background(), cfg, script, bundlePath, nil); err != nil {
		t.Fatalf("defaultDSHProfileBundleInstall with Harness PATH pnpm: %v", err)
	}
	if status := inspectDSHProfile(cfg, nil); !status.OK() {
		t.Fatalf("profile after install = %+v", status)
	}

	// Even if the precheck passed but dsh reports pnpm missing, replace the raw
	// dsh output with the same guidance.
	splitBody := "#!/bin/sh\n" +
		"echo \"dsh: initialized profile multica at $DSH_HOME/profiles/multica\"\n" +
		"echo \"spawn pnpm ENOENT\" >&2\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(splitBody), 0o755); err != nil {
		t.Fatal(err)
	}
	err = defaultDSHProfileBundleInstall(context.Background(), cfg, script, bundlePath, nil)
	if err == nil {
		t.Fatal("expected mapped missing pnpm error")
	}
	if !strings.Contains(err.Error(), "npm install -g pnpm") || strings.Contains(err.Error(), "spawn pnpm ENOENT") {
		t.Fatalf("dsh pnpm failure was not mapped to guidance: %q", err.Error())
	}
}

func TestApplyHarnessVersionDSHPnpmMissingReportsFullGuidance(t *testing.T) {
	env, root := setupHarnessTestEnv(t, map[string]string{"dsh": "0.2.2-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	bundlePath := filepath.Join(home, "bundles", "dsh-runtime.tgz")
	writeDSHTestBundle(t, bundlePath, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	writeHarnessFile(t, filepath.Join(dshHome, "profiles", "multica", "cordis.patch.yml"), []byte("- id: llm-pi-ai\n"))
	cfg := dshProfileTestConfig(env, dshHome, bundlePath)
	if _, err := ensureHarnessInitialized(cfg); err != nil {
		t.Fatal(err)
	}
	dshBin := filepath.Join(root, "versions", "dsh", "0.2.2-rc.5", "bin", "dsh")
	script := "#!/bin/sh\n" +
		"echo 0.2.2-rc.5\n" +
		"if [ \"$1\" = \"plugin\" ]; then\n" +
		"  printf ran > \"$DSH_HOME/dsh-plugin-ran\"\n" +
		"  echo \"dsh: initialized profile multica at $DSH_HOME/profiles/multica\"\n" +
		"  echo \"spawn pnpm ENOENT\" >&2\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(dshBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Keep npm offline so automatic repair cannot fetch pnpm from a registry
	// on a networked test host.
	cfg.Environ = func() []string {
		return []string{
			"HOME=" + home,
			"PATH=" + emptyBin,
			"DSH_HOME=" + dshHome,
			"NPM_CONFIG_OFFLINE=true",
			harnessDSHProfileBundleEnv + "=" + bundlePath,
		}
	}
	cfg.LookPath = func(string) (string, error) { return "", os.ErrNotExist }

	tool, _ := harnessToolByID("dsh")
	res := applyHarnessVersion(context.Background(), cfg, tool, harnessActionSwitch, "0.2.2-rc.5")
	if res.OK || res.Steps[1].Status != harnessStepFailed {
		t.Fatalf("missing pnpm switch result = %+v", res)
	}
	if _, statErr := os.Stat(filepath.Join(dshHome, "dsh-plugin-ran")); !os.IsNotExist(statErr) {
		t.Fatalf("dsh plugin ran despite missing pnpm precheck (stat err=%v)", statErr)
	}
	for _, want := range []string{
		"pnpm",
		"npm install -g pnpm",
		"~/.config/multica-web/env",
		"PATH=/path/to/bin:/usr/local/bin:/usr/bin:/bin",
		"systemctl --user restart multica-web.service",
		"~/.dsh/profiles/multica/.plugin-manager/logs/pnpm.log",
		"已保留当前版本 0.2.2-rc.5",
	} {
		if !strings.Contains(res.Error, want) {
			t.Fatalf("missing pnpm switch error missing %q: %q", want, res.Error)
		}
	}
	for _, forbidden := range []string{"spawn pnpm ENOENT", "initialized profile", "dsh plugin --profile"} {
		if strings.Contains(res.Error, forbidden) {
			t.Fatalf("missing pnpm switch error leaked dsh output %q: %q", forbidden, res.Error)
		}
	}
}

func TestExtractDSHProbeFailureDetailProfileDoesNotExist(t *testing.T) {
	stderr := "Error: profile \"multica\" does not exist\n" +
		"    at loadProfile (file:///opt/dsh/lib/index.js:10:2)\n" +
		"    at async main (file:///opt/dsh/bin/dsh.js:3:1)\n"
	detail := extractDSHProbeFailureDetail(stderr, "")
	if !strings.Contains(detail, "缺少 DSH profile") || !strings.Contains(detail, harnessDSHPluginPackage) {
		t.Fatalf("profile failure detail = %q", detail)
	}
	if strings.Contains(detail, "index.js") || strings.Contains(detail, "loadProfile") {
		t.Fatalf("profile failure detail leaked stack: %q", detail)
	}
}

func TestHarnessNotInstalledCardAndDaemonRuntime(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"codex": "1.0.0"})
	cfg := dshProfileTestConfig(env, "", "")
	selection := emptyHarnessSelection()
	tool, _ := harnessToolByID("dsh")
	view := buildHarnessToolView(cfg, selection, tool)
	if view.Executable || view.ExecutableText != "未安装" || view.ExecutableTone() != "muted" {
		t.Fatalf("missing dsh card view = %+v", view)
	}
	target, _ := ParseCredentialTarget("https://example.test")
	daemonEnv := daemonEnvironment(cfg, ConnectionModeInherited, target)
	runtime := buildHarnessDaemonRuntime(cfg, tool, view, selection, sanitizedDaemonStatus{Agents: []string{"codex"}}, true, true, daemonEnv)
	if !runtime.NotInstalled || runtime.NeedsRestart || runtime.ProfileProbeChecked || runtime.Mismatch {
		t.Fatalf("missing dsh daemon runtime = %+v", runtime)
	}
	if runtime.StatusLabel() != "未安装" || runtime.StatusTone() != "muted" {
		t.Fatalf("missing dsh status = %q/%q", runtime.StatusLabel(), runtime.StatusTone())
	}
	if runtime.Message != "" || runtime.Hint != "" {
		t.Fatalf("missing dsh should not warn: message=%q hint=%q", runtime.Message, runtime.Hint)
	}
	// A leftover selection must not turn a missing install into a compatibility warning.
	writeDSHPluginManifest(t, env.cfg.Home, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	stale := emptyHarnessSelection()
	stale.Initial["dsh"] = "0.4.1-alpha.1"
	stale.Current["dsh"] = "0.4.1-alpha.1"
	staleView := buildHarnessToolView(cfg, stale, tool)
	staleRuntime := buildHarnessDaemonRuntime(cfg, tool, staleView, stale, sanitizedDaemonStatus{Agents: []string{"codex"}}, true, true, daemonEnv)
	if !staleRuntime.NotInstalled || staleRuntime.CompatIncompatible || staleRuntime.ShowWarning() || staleRuntime.NeedsRestart {
		t.Fatalf("stale-selection missing dsh runtime = %+v", staleRuntime)
	}
	if staleRuntime.StatusLabel() != "未安装" || staleRuntime.StatusTone() != "muted" {
		t.Fatalf("stale-selection missing dsh status = %q/%q", staleRuntime.StatusLabel(), staleRuntime.StatusTone())
	}

	// The overview shell marks tools absent from PATH as 未安装 immediately.
	pageCfg := env.cfg
	pageCfg.LookPath = func(name string) (string, error) {
		if name == "dsh" {
			return "", os.ErrNotExist
		}
		return "/usr/local/bin/" + name, nil
	}
	shell := CollectOverviewShellWithState(pageCfg, nil)
	for _, cli := range shell.CLIs {
		if cli.Name == "dsh" {
			if cli.Status != "未安装" || cli.Version != "未安装" {
				t.Fatalf("overview shell dsh = %+v", cli)
			}
		}
	}
	srv, err := New(pageCfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	page := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("overview page status = %d", page.Code)
	}
	if !strings.Contains(page.Body.String(), `data-cli-name="dsh" data-cli-state="missing"`) {
		t.Fatalf("overview page missing dsh state attr")
	}
}
