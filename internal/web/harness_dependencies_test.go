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

func writeDependencyTestScript(t *testing.T, path, version string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\necho " + version + "\nexit 0\n"
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

type dependencyTarEntry struct {
	name    string
	mode    int64
	content string
}

func writeDependencyTestTarball(t *testing.T, path string, entries []dependencyTarEntry) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, entry := range entries {
		mode := entry.mode
		if mode == 0 {
			mode = 0o644
		}
		if err := tw.WriteHeader(&tar.Header{Name: entry.name, Mode: mode, Size: int64(len(entry.content))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(entry.content)); err != nil {
			t.Fatal(err)
		}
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

func writeDependencyTestBundle(t *testing.T, path, name, version, binRel string) {
	t.Helper()
	manifest, err := json.Marshal(map[string]any{
		"name":    name,
		"version": version,
		"bin":     map[string]string{name: binRel},
	})
	if err != nil {
		t.Fatal(err)
	}
	writeDependencyTestTarball(t, path, []dependencyTarEntry{
		{name: "package/package.json", content: string(manifest)},
		{name: "package/" + binRel, mode: 0o755, content: "#!/bin/sh\necho " + version + "\nexit 0\n"},
	})
}

func setDependencyTestPATH(cfg *Config, dirs ...string) {
	home := cfg.Home
	pathValue := strings.Join(dirs, string(os.PathListSeparator))
	cfg.Env = func(string) string { return "" }
	cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + pathValue}
	}
}

func writeDependencyBrokenScript(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\necho broken >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func newDependencyTestConfig(t *testing.T) (*testEnv, Config) {
	t.Helper()
	env := newTestEnv(t)
	cfg := env.cfg
	cfg.HarnessDir = filepath.Join(env.dir, "deps-harness")
	cfg.HarnessImageDir = filepath.Join(env.dir, "deps-image")
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	home := cfg.Home
	cfg.Env = func(string) string { return "" }
	cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + emptyBin}
	}
	cfg.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	cfg.RunCommand = nil
	return env, cfg.withDefaults()
}

func TestHarnessDependencyViewsReportStatesAndHints(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	harnessBin := harnessBinDir(cfg)
	writeDependencyTestScript(t, filepath.Join(harnessBin, "node"), "24.1.0")
	writeDependencyTestScript(t, filepath.Join(cfg.Home, ".local", "bin", "npm"), "11.2.0")
	// An executable that exists but fails --version must be "unavailable", not
	// mistaken for a usable pnpm.
	writeDependencyBrokenScript(t, filepath.Join(harnessBin, "pnpm"))
	// corepack is optional: missing must not request repair.
	views := harnessDependencyViews(cfg, nil)
	if len(views) != 4 {
		t.Fatalf("dependency views = %+v", views)
	}
	byName := map[string]HarnessDependencyView{}
	for _, view := range views {
		byName[view.Name] = view
	}
	node := byName["node"]
	if !node.Available || node.State != harnessDepStateOK || node.Version != "24.1.0" || !node.Required {
		t.Fatalf("node view = %+v", node)
	}
	npm := byName["npm"]
	if !npm.Available || npm.Version != "11.2.0" || !strings.Contains(npm.Display, "~/.local/bin/npm") {
		t.Fatalf("npm view = %+v", npm)
	}
	pnpm := byName["pnpm"]
	if pnpm.Available || pnpm.State != harnessDepStateUnavailable || !pnpm.Required {
		t.Fatalf("pnpm view = %+v", pnpm)
	}
	if pnpm.StateLabel() != "不可用" || pnpm.Tone() != "warn" || !strings.Contains(pnpm.Detail, "--version") {
		t.Fatalf("pnpm presentation = %+v detail=%q", pnpm, pnpm.Detail)
	}
	if !strings.Contains(pnpm.RepairHint, "MULTICA_PNPM_BUNDLE") && !strings.Contains(pnpm.RepairHint, "npm") {
		t.Fatalf("pnpm repair hint = %q", pnpm.RepairHint)
	}
	corepack := byName["corepack"]
	if corepack.Available || corepack.Required || corepack.State != harnessDepStateMissing || corepack.StateLabel() != "未检测到" {
		t.Fatalf("corepack view = %+v", corepack)
	}
	page := HarnessPageView{Dependencies: views}
	if !page.DependenciesNeedRepair() || page.DependenciesTone() != "warn" || page.DependenciesLabel() != "需要处理" {
		t.Fatalf("needs repair = %v tone=%q label=%q", page.DependenciesNeedRepair(), page.DependenciesTone(), page.DependenciesLabel())
	}

	// Repairing pnpm (fixture) clears the warning; optional corepack missing
	// still does not block.
	writeDependencyTestScript(t, filepath.Join(harnessBin, "pnpm"), "10.34.10")
	views = harnessDependencyViews(cfg, nil)
	page = HarnessPageView{Dependencies: views}
	if page.DependenciesNeedRepair() || page.DependenciesTone() != "ok" || page.DependenciesLabel() != "依赖就绪" {
		t.Fatalf("after repair needs repair = %v tone=%q", page.DependenciesNeedRepair(), page.DependenciesTone())
	}
	_ = env
}

func TestRepairHarnessDependenciesInstallsBundledOfflinePackages(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	writeDependencyTestScript(t, filepath.Join(harnessBinDir(cfg), "node"), "24.1.0")
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "npm"))
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "pnpm"))
	writeDependencyTestBundle(t, filepath.Join(cfg.DataDir, "deps", "npm.tgz"), "npm", "11.8.0", "bin/npm-cli.js")
	writeDependencyTestBundle(t, filepath.Join(cfg.DataDir, "deps", "pnpm.tgz"), "pnpm", "10.34.10", "bin/pnpm.cjs")

	report := repairHarnessDependencies(context.Background(), cfg, nil, nil)
	if !report.OK || !report.Changed || len(report.Results) != 2 {
		t.Fatalf("repair report = %+v", report)
	}
	for _, result := range report.Results {
		if !result.OK || !result.Changed || result.Strategy != "bundled" {
			t.Fatalf("repair result = %+v", result)
		}
		if result.Dependency == nil || !result.Dependency.Available {
			t.Fatalf("repair dependency = %+v", result.Dependency)
		}
	}
	depByID := map[string]HarnessDependencyView{}
	for _, dep := range report.Dependencies {
		depByID[dep.Name] = dep
	}
	if dep := depByID["npm"]; !dep.Available || dep.Version != "11.8.0" || dep.Path != filepath.Join(harnessBinDir(cfg), "npm") {
		t.Fatalf("repaired npm = %+v", dep)
	}
	if dep := depByID["pnpm"]; !dep.Available || dep.Version != "10.34.10" || dep.Path != filepath.Join(harnessBinDir(cfg), "pnpm") {
		t.Fatalf("repaired pnpm = %+v", dep)
	}
	// The installed package and links live under the user-writable Harness
	// prefix, need no root, and are directly executable.
	for _, name := range []string{"npm", "pnpm"} {
		link := filepath.Join(harnessBinDir(cfg), name)
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s link = %v err=%v", name, info, err)
		}
		target, err := filepath.EvalSymlinks(link)
		if err != nil || !strings.HasPrefix(target, cfg.HarnessDir) {
			t.Fatalf("%s link target = %q err=%v", name, target, err)
		}
	}
	// A second repair is a no-op and reports existing.
	again := repairHarnessDependencies(context.Background(), cfg, nil, nil)
	if !again.OK || again.Changed {
		t.Fatalf("second repair = %+v", again)
	}
	for _, result := range again.Results {
		if result.Strategy != "existing" {
			t.Fatalf("second repair result = %+v", result)
		}
	}
	_ = env
}

func TestRepairHarnessDependenciesReusesNodeBundledNPM(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	prefix := filepath.Join(env.dir, "node-prefix")
	nodePath := filepath.Join(prefix, "bin", "node")
	if err := os.MkdirAll(filepath.Dir(nodePath), 0o755); err != nil {
		t.Fatal(err)
	}
	nodeBody := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 24.2.0; exit 0; fi\n" +
		"echo 11.5.0\nexit 0\n"
	if err := os.WriteFile(nodePath, []byte(nodeBody), 0o755); err != nil {
		t.Fatal(err)
	}
	cliRel := filepath.Join("lib", "node_modules", "npm", "bin", "npm-cli.js")
	cliPath := filepath.Join(prefix, cliRel)
	writeDependencyTestScript(t, cliPath, "11.5.0")
	setDependencyTestPATH(&cfg, filepath.Join(prefix, "bin"))
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "npm"))

	report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"npm"})
	if !report.OK || !report.Changed || len(report.Results) != 1 {
		t.Fatalf("npm repair report = %+v", report)
	}
	result := report.Results[0]
	if result.Strategy != "node-npm" || !result.OK || result.Dependency == nil || result.Dependency.Version != "11.5.0" {
		t.Fatalf("node npm repair result = %+v", result)
	}
	wrapper, err := os.ReadFile(filepath.Join(harnessBinDir(cfg), "npm"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(wrapper), cliPath) || !strings.Contains(string(wrapper), nodePath) {
		t.Fatalf("npm wrapper = %q", wrapper)
	}
}

func TestRepairHarnessDependenciesPnpmViaCorepackThenNPMFallback(t *testing.T) {
	t.Run("corepack", func(t *testing.T) {
		env, cfg := newDependencyTestConfig(t)
		prefixBin := filepath.Join(env.dir, "corepack-prefix", "bin")
		writeDependencyTestScript(t, filepath.Join(prefixBin, "node"), "24.0.0")
		setDependencyTestPATH(&cfg, prefixBin)
		writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "pnpm"))
		corepackPath := filepath.Join(prefixBin, "corepack")
		body := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then echo 0.35.0; exit 0; fi\n" +
			"if [ \"$1\" = \"enable\" ]; then\n" +
			"  dir=\"\"\n" +
			"  shift\n" +
			"  while [ $# -gt 0 ]; do\n" +
			"    if [ \"$1\" = \"--install-directory\" ]; then dir=\"$2\"; shift 2; continue; fi\n" +
			"    shift\n" +
			"  done\n" +
			"  [ -n \"$dir\" ] || exit 2\n" +
			"  mkdir -p \"$dir\"\n" +
			"  printf '#!/bin/sh\\necho 10.9.0\\nexit 0\\n' > \"$dir/pnpm\"\n" +
			"  chmod 0755 \"$dir/pnpm\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		if err := os.WriteFile(corepackPath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"pnpm"})
		if !report.OK || !report.Changed || len(report.Results) != 1 {
			t.Fatalf("corepack repair report = %+v", report)
		}
		result := report.Results[0]
		if result.Strategy != "corepack" || result.Dependency == nil || result.Dependency.Version != "10.9.0" {
			t.Fatalf("corepack repair result = %+v", result)
		}
	})

	t.Run("corepack-relative-symlink", func(t *testing.T) {
		env, cfg := newDependencyTestConfig(t)
		prefixBin := filepath.Join(env.dir, "corepack-symlink-prefix", "bin")
		writeDependencyTestScript(t, filepath.Join(prefixBin, "node"), "24.0.0")
		setDependencyTestPATH(&cfg, prefixBin)
		corepackPath := filepath.Join(prefixBin, "corepack")
		body := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then echo 0.37.0; exit 0; fi\n" +
			"if [ \"$1\" = \"enable\" ]; then\n" +
			"  dir=\"\"\n" +
			"  shift\n" +
			"  while [ $# -gt 0 ]; do\n" +
			"    if [ \"$1\" = \"--install-directory\" ]; then dir=\"$2\"; shift 2; continue; fi\n" +
			"    shift\n" +
			"  done\n" +
			"  [ -n \"$dir\" ] || exit 2\n" +
			"  mkdir -p \"$dir/..\"\n" +
			"  printf '#!/bin/sh\\necho 10.7.0\\nexit 0\\n' > \"$dir/../corepack-pnpm-target\"\n" +
			"  chmod 0755 \"$dir/../corepack-pnpm-target\"\n" +
			"  ln -s \"../corepack-pnpm-target\" \"$dir/pnpm\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		if err := os.WriteFile(corepackPath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"pnpm"})
		if !report.OK || !report.Changed || len(report.Results) != 1 {
			t.Fatalf("corepack relative symlink repair report = %+v", report)
		}
		result := report.Results[0]
		if result.Strategy != "corepack" || result.Dependency == nil || result.Dependency.Version != "10.7.0" {
			t.Fatalf("corepack relative symlink result = %+v", result)
		}
		entry := filepath.Join(harnessBinDir(cfg), "pnpm")
		if info, err := os.Stat(entry); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			t.Fatalf("corepack repaired entry = %v err=%v", info, err)
		}
		if target, err := os.Readlink(entry); err == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(entry), target)
			}
			if _, err := os.Stat(target); err != nil {
				t.Fatalf("corepack repaired entry is dangling -> %s: %v", target, err)
			}
		}
	})

	t.Run("corepack-dangling-shim-leaves-no-entry", func(t *testing.T) {
		env, cfg := newDependencyTestConfig(t)
		prefixBin := filepath.Join(env.dir, "corepack-dangling-prefix", "bin")
		writeDependencyTestScript(t, filepath.Join(prefixBin, "node"), "24.0.0")
		setDependencyTestPATH(&cfg, prefixBin)
		corepackPath := filepath.Join(prefixBin, "corepack")
		body := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then echo 0.37.0; exit 0; fi\n" +
			"if [ \"$1\" = \"enable\" ]; then\n" +
			"  dir=\"\"\n" +
			"  shift\n" +
			"  while [ $# -gt 0 ]; do\n" +
			"    if [ \"$1\" = \"--install-directory\" ]; then dir=\"$2\"; shift 2; continue; fi\n" +
			"    shift\n" +
			"  done\n" +
			"  [ -n \"$dir\" ] || exit 2\n" +
			"  ln -s \"../does-not-exist-target\" \"$dir/pnpm\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		if err := os.WriteFile(corepackPath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"pnpm"})
		if report.OK || report.Changed {
			t.Fatalf("dangling corepack shim report = %+v", report)
		}
		entry := filepath.Join(harnessBinDir(cfg), "pnpm")
		if _, err := os.Lstat(entry); !os.IsNotExist(err) {
			t.Fatalf("dangling corepack shim left entry %s: %v", entry, err)
		}
		entries, _ := os.ReadDir(harnessBinDir(cfg))
		for _, item := range entries {
			if strings.Contains(item.Name(), "corepack") || strings.Contains(item.Name(), "pnpm") {
				t.Fatalf("dangling corepack shim left temporary entry %q", item.Name())
			}
		}
	})

	t.Run("npm-fallback", func(t *testing.T) {
		env, cfg := newDependencyTestConfig(t)
		prefixBin := filepath.Join(env.dir, "npm-prefix", "bin")
		writeDependencyTestScript(t, filepath.Join(prefixBin, "node"), "24.0.0")
		writeDependencyTestScript(t, filepath.Join(prefixBin, "corepack"), "0.35.0")
		setDependencyTestPATH(&cfg, prefixBin)
		writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "pnpm"))
		npmPath := filepath.Join(prefixBin, "npm")
		body := "#!/bin/sh\n" +
			"if [ \"$1\" = \"--version\" ]; then echo 11.0.0; exit 0; fi\n" +
			"if [ \"$1\" = \"install\" ]; then\n" +
			"  prefix=\"\"\n" +
			"  shift\n" +
			"  while [ $# -gt 0 ]; do\n" +
			"    if [ \"$1\" = \"--prefix\" ]; then prefix=\"$2\"; shift 2; continue; fi\n" +
			"    shift\n" +
			"  done\n" +
			"  [ -n \"$prefix\" ] || exit 2\n" +
			"  mkdir -p \"$prefix/bin\"\n" +
			"  printf '#!/bin/sh\\necho 10.8.0\\nexit 0\\n' > \"$prefix/bin/pnpm\"\n" +
			"  chmod 0755 \"$prefix/bin/pnpm\"\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 1\n"
		if err := os.WriteFile(npmPath, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		// corepack exists but its enable must fail; repair must fall back to npm.
		cpBody := "#!/bin/sh\necho 0.35.0\nexit 0\n"
		if err := os.WriteFile(filepath.Join(prefixBin, "corepack"), []byte(cpBody), 0o755); err != nil {
			t.Fatal(err)
		}
		report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"pnpm"})
		if !report.OK || !report.Changed || len(report.Results) != 1 {
			t.Fatalf("npm fallback repair report = %+v", report)
		}
		result := report.Results[0]
		if result.Strategy != "npm" || result.Dependency == nil || result.Dependency.Version != "10.8.0" {
			t.Fatalf("npm fallback repair result = %+v", result)
		}
		if len(result.Attempts) < 1 || !strings.Contains(strings.Join(result.Attempts, " "), "corepack") {
			t.Fatalf("npm fallback attempts = %+v", result.Attempts)
		}
	})
}

func TestRepairHarnessDependenciesDegradesWithoutRepairSource(t *testing.T) {
	_, cfg := newDependencyTestConfig(t)
	// Override the host's /usr/bin/node lookup with a broken executable so the
	// "Node unavailable" branch is deterministic on machines that have Node.
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "node"))
	report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"npm", "pnpm"})
	if report.OK || report.Changed {
		t.Fatalf("repair without node = %+v", report)
	}
	if !strings.Contains(report.Message, "node") || !strings.Contains(report.Message, "PATH") {
		t.Fatalf("missing-node message = %q", report.Message)
	}
	for _, result := range report.Results {
		if result.OK || !strings.Contains(result.Detail, "Node") {
			t.Fatalf("missing-node result = %+v", result)
		}
	}

	// With Node present but no bundle/corepack/npm, repair returns a clear
	// manual fallback without creating fake executables.
	writeDependencyTestScript(t, filepath.Join(harnessBinDir(cfg), "node"), "24.0.0")
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "npm"))
	report = repairHarnessDependencies(context.Background(), cfg, nil, []string{"npm"})
	if report.OK || report.Changed || len(report.Results) != 1 {
		t.Fatalf("unrepairable npm report = %+v", report)
	}
	result := report.Results[0]
	if result.OK || result.Changed || result.Strategy != "" {
		t.Fatalf("unrepairable npm result = %+v", result)
	}
	for _, want := range []string{"MULTICA_NPM_BUNDLE", "~/.config/multica-web/env", "npm"} {
		if !strings.Contains(result.Detail, want) {
			t.Fatalf("unrepairable npm detail missing %q: %q", want, result.Detail)
		}
	}
	brokenNPM := filepath.Join(harnessBinDir(cfg), "npm")
	if info, err := os.Lstat(brokenNPM); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("failed repair replaced the broken npm entry with a link: %v err=%v", info, err)
	}
	if raw, err := os.ReadFile(brokenNPM); err != nil || !strings.Contains(string(raw), "broken") {
		t.Fatalf("failed repair changed npm entry content: %q err=%v", raw, err)
	}
	if !strings.Contains(report.Message, "MULTICA_PNPM_BUNDLE") {
		t.Fatalf("report message fallback = %q", report.Message)
	}
}

func TestInstallHarnessDependencyFromBundleRejectsUnsafeOrInvalidArchives(t *testing.T) {
	_, cfg := newDependencyTestConfig(t)
	writeDependencyTestScript(t, filepath.Join(harnessBinDir(cfg), "node"), "24.0.0")

	escapePath := filepath.Join(cfg.HarnessDir, "escape.txt")
	traversal := filepath.Join(t.TempDir(), "traversal.tgz")
	manifest := `{"name":"npm","version":"11.0.0","bin":{"npm":"bin/npm-cli.js"}}`
	writeDependencyTestTarball(t, traversal, []dependencyTarEntry{
		{name: "package/package.json", content: manifest},
		{name: "package/bin/npm-cli.js", mode: 0o755, content: "#!/bin/sh\necho 11.0.0\n"},
		{name: "package/../../escape.txt", content: "escaped"},
	})
	if err := installHarnessDependencyFromBundle(cfg, "npm", traversal); err == nil || !strings.Contains(err.Error(), "越界") {
		t.Fatalf("traversal bundle error = %v", err)
	}
	if _, err := os.Stat(escapePath); !os.IsNotExist(err) {
		t.Fatalf("traversal archive wrote escape file: %v", err)
	}

	wrongName := filepath.Join(t.TempDir(), "wrong-name.tgz")
	writeDependencyTestBundle(t, wrongName, "not-npm", "1.0.0", "bin/npm-cli.js")
	if err := installHarnessDependencyFromBundle(cfg, "npm", wrongName); err == nil || !strings.Contains(err.Error(), "包名") {
		t.Fatalf("wrong package error = %v", err)
	}

	noBin := filepath.Join(t.TempDir(), "no-bin.tgz")
	writeDependencyTestTarball(t, noBin, []dependencyTarEntry{
		{name: "package/package.json", content: `{"name":"pnpm","version":"10.0.0"}`},
	})
	if err := installHarnessDependencyFromBundle(cfg, "pnpm", noBin); err == nil || !strings.Contains(err.Error(), "可执行入口") {
		t.Fatalf("missing bin error = %v", err)
	}

	badAbs := filepath.Join(t.TempDir(), "abs-bin.tgz")
	writeDependencyTestTarball(t, badAbs, []dependencyTarEntry{
		{name: "package/package.json", content: `{"name":"npm","version":"11.0.0","bin":{"npm":"/etc/passwd"}}`},
	})
	if err := installHarnessDependencyFromBundle(cfg, "npm", badAbs); err == nil || !strings.Contains(err.Error(), "入口") {
		t.Fatalf("absolute bin error = %v", err)
	}

	broken := filepath.Join(t.TempDir(), "broken.tgz")
	writeDependencyTestBundle(t, broken, "npm", "11.0.0", "bin/npm-cli.js")
	if err := os.WriteFile(broken, []byte("not-gzip"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := installHarnessDependencyFromBundle(cfg, "npm", broken); err == nil || !strings.Contains(err.Error(), "tar.gz") {
		t.Fatalf("broken archive error = %v", err)
	}
}

func TestResolveHarnessDependencyBundleOverrideAndDisable(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	writeDependencyTestScript(t, filepath.Join(harnessBinDir(cfg), "node"), "24.0.0")
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "npm"))
	bundled := filepath.Join(cfg.DataDir, "deps", "npm.tgz")
	writeDependencyTestBundle(t, bundled, "npm", "11.0.0", "bin/npm-cli.js")

	auto := resolveHarnessDependencyBundle(cfg, "npm")
	if auto.Path != bundled || auto.Source != harnessDependencySourceData || auto.Configured {
		t.Fatalf("bundled dependency resolution = %+v", auto)
	}

	explicit := filepath.Join(env.dir, "custom-npm.tgz")
	cfg.Env = func(name string) string {
		if name == harnessNpmBundleEnv {
			return explicit
		}
		return ""
	}
	overridden := resolveHarnessDependencyBundle(cfg, "npm")
	if overridden.Path != explicit || overridden.Source != harnessDependencySourceEnv || !overridden.Configured {
		t.Fatalf("explicit dependency resolution = %+v", overridden)
	}

	// Explicit empty value disables the bundled archive.
	var baseEnv []string
	cfg.Env = func(string) string { return "" }
	cfg.Environ = func() []string {
		if baseEnv == nil {
			baseEnv = []string{"HOME=" + cfg.Home, "PATH=/usr/bin:/bin", harnessNpmBundleEnv + "="}
		}
		return baseEnv
	}
	disabled := resolveHarnessDependencyBundle(cfg, "npm")
	if disabled.Path != "" || !disabled.Configured || disabled.Source != harnessDependencySourceEnv {
		t.Fatalf("disabled dependency resolution = %+v", disabled)
	}
	report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"npm"})
	if report.OK {
		t.Fatalf("disabled bundled archive still repaired npm: %+v", report)
	}
	if !strings.Contains(strings.Join(report.Results[0].Attempts, " "), "跳过") {
		t.Fatalf("disabled bundle attempts = %+v", report.Results[0].Attempts)
	}
}

func TestDefaultDSHProfileBundleInstallAutoRepairsMissingPnpm(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.2.2-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	bundlePath := filepath.Join(home, "bundles", "dsh-runtime.tgz")
	writeDSHTestBundle(t, bundlePath, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := dshProfileTestConfig(env, dshHome, bundlePath)
	cfg.RunCommand = nil
	cfg.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + emptyBin, "DSH_HOME=" + dshHome, harnessDSHProfileBundleEnv + "=" + bundlePath}
	}
	writeDependencyTestScript(t, filepath.Join(cfg.HarnessDir, "bin", "node"), "24.0.0")
	writeDependencyBrokenScript(t, filepath.Join(cfg.HarnessDir, "bin", "pnpm"))
	writeDependencyTestBundle(t, filepath.Join(cfg.DataDir, "deps", "pnpm.tgz"), "pnpm", "10.34.10", "bin/pnpm.cjs")

	script := filepath.Join(env.dir, "fake-dsh")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"--profile\" ] && [ \"$3\" = \"multica\" ] && [ \"$4\" = \"add\" ]; then\n" +
		"  [ -f \"$5\" ] || exit 2\n" +
		"  mkdir -p \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime\"\n" +
		"  printf '%s' '{\"name\":\"@multica-ai/dsh-runtime\",\"version\":\"0.2.1-private.1\",\"engines\":{\"dsh\":\">=0.2.2-rc.1 <0.3.0\"}}' > \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime/package.json\"\n" +
		"  printf '%s' '{\"name\":\"dsh-profile-multica\",\"dsh\":{\"profile\":{\"bundles\":[\"@multica-ai/dsh-runtime\"]}}}' > \"$DSH_HOME/profiles/multica/package.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := defaultDSHProfileBundleInstall(context.Background(), cfg, script, bundlePath, nil); err != nil {
		t.Fatalf("DSH install with offline pnpm repair: %v", err)
	}
	if status := inspectDSHProfile(cfg, nil); !status.OK() {
		t.Fatalf("profile after auto-repaired install = %+v", status)
	}
	link := filepath.Join(cfg.HarnessDir, "bin", "pnpm")
	if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("auto-repaired pnpm link = %v err=%v", info, err)
	}
}

func TestDefaultDSHProfileBundleInstallPreservesCorepackHomeForPnpmShim(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.2.2-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	home := env.cfg.Home
	dshHome := filepath.Join(home, ".dsh")
	bundlePath := filepath.Join(home, "bundles", "dsh-runtime.tgz")
	writeDSHTestBundle(t, bundlePath, harnessDSHPluginPackage, "0.2.1-private.1", ">=0.2.2-rc.1 <0.3.0")
	cfg := dshProfileTestConfig(env, dshHome, bundlePath)
	isolatedCorepack := filepath.Join(env.dir, "dsh-corepack-home")
	if err := os.MkdirAll(isolatedCorepack, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(isolatedCorepack, "pnpm-12.31.0.sha512"), []byte("cached"), 0o644); err != nil {
		t.Fatal(err)
	}
	pnpmPath := filepath.Join(home, ".local", "bin", "pnpm")
	writeHarnessFile(t, pnpmPath, []byte("#!/bin/sh\n"+
		"if [ \"$1\" != \"--version\" ]; then exit 2; fi\n"+
		"if [ \"$HOME\" != "+shellSingleQuote(home)+" ]; then echo missing-home >&2; exit 3; fi\n"+
		"if [ \"$COREPACK_HOME\" != "+shellSingleQuote(isolatedCorepack)+" ]; then echo 'Downloading the pnpm 12.31.0 binary for linux-x64...' >&2; exit 4; fi\n"+
		"if [ ! -f \"$COREPACK_HOME/pnpm-12.31.0.sha512\" ]; then echo cache-missing >&2; exit 5; fi\n"+
		"echo 12.31.0\nexit 0\n"))
	if err := os.Chmod(pnpmPath, 0o755); err != nil {
		t.Fatal(err)
	}
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Environ = func() []string {
		return []string{
			"HOME=" + home,
			"PATH=" + emptyBin,
			"DSH_HOME=" + dshHome,
			"COREPACK_HOME=" + isolatedCorepack,
			harnessDSHProfileBundleEnv + "=" + bundlePath,
		}
	}
	script := filepath.Join(env.dir, "fake-dsh")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"plugin\" ] && [ \"$2\" = \"--profile\" ] && [ \"$3\" = \"multica\" ] && [ \"$4\" = \"add\" ]; then\n" +
		"  pnpm --version >/dev/null || exit 9\n" +
		"  mkdir -p \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime\"\n" +
		"  printf '%s' '{\"name\":\"@multica-ai/dsh-runtime\",\"version\":\"0.2.1-private.1\",\"engines\":{\"dsh\":\">=0.2.2-rc.1 <0.3.0\"}}' > \"$DSH_HOME/profiles/multica/node_modules/@multica-ai/dsh-runtime/package.json\"\n" +
		"  printf '%s' '{\"name\":\"dsh-profile-multica\",\"dsh\":{\"profile\":{\"bundles\":[\"@multica-ai/dsh-runtime\"]}}}' > \"$DSH_HOME/profiles/multica/package.json\"\n" +
		"  exit 0\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := defaultDSHProfileBundleInstall(context.Background(), cfg, script, bundlePath, nil); err != nil {
		t.Fatalf("DSH install with isolated COREPACK_HOME failed: %v", err)
	}
	if status := inspectDSHProfile(cfg, nil); !status.OK() {
		t.Fatalf("profile after cached pnpm install = %+v", status)
	}
}

func TestDefaultHarnessInstallPackageAutoRepairsAndUsesNPM(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	prefix := filepath.Join(env.dir, "node-prefix")
	nodePath := filepath.Join(prefix, "bin", "node")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 24.0.0; exit 0; fi\n" +
		"case \"$1\" in *npm-cli.js)\n" +
		"  if [ \"$2\" = \"--version\" ]; then echo 11.5.0; exit 0; fi\n" +
		"  if [ \"$2\" = \"install\" ]; then\n" +
		"    printf ran > \"" + filepath.Join(env.dir, "npm-install-ran") + "\"\n" +
		"    exit 0\n" +
		"  fi\n" +
		";; esac\n" +
		"exit 1\n"
	if err := os.MkdirAll(filepath.Dir(nodePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nodePath, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	writeDependencyTestScript(t, filepath.Join(prefix, "lib", "node_modules", "npm", "bin", "npm-cli.js"), "11.5.0")
	setDependencyTestPATH(&cfg, filepath.Join(prefix, "bin"))
	writeDependencyBrokenScript(t, filepath.Join(harnessBinDir(cfg), "npm"))
	stageDir := filepath.Join(env.dir, "stage")
	tarball := filepath.Join(env.dir, "tool.tgz")
	if err := os.WriteFile(tarball, []byte("placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.HarnessRegistry = "https://registry.example.test"
	if err := defaultHarnessInstallPackage(context.Background(), cfg, "dsh", "0.3.0", tarball, stageDir); err != nil {
		t.Fatalf("defaultHarnessInstallPackage auto-repair: %v", err)
	}
	if _, err := os.Stat(filepath.Join(env.dir, "npm-install-ran")); err != nil {
		t.Fatalf("repaired npm did not run install: %v", err)
	}
	npmEntry := filepath.Join(harnessBinDir(cfg), "npm")
	info, err := os.Lstat(npmEntry)
	if err != nil || info.Mode()&0o111 == 0 || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("repaired npm wrapper = %v err=%v", info, err)
	}
	if raw, err := os.ReadFile(npmEntry); err != nil || !strings.Contains(string(raw), "npm-cli.js") {
		t.Fatalf("repaired npm wrapper content = %q err=%v", raw, err)
	}
}

func TestRepairHarnessDependenciesPreservesFallbackGuidanceAfterLongError(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	prefixBin := filepath.Join(env.dir, "long-error-prefix", "bin")
	writeDependencyTestScript(t, filepath.Join(prefixBin, "node"), "24.0.0")
	npmPath := filepath.Join(prefixBin, "npm")
	body := "#!/bin/sh\n" +
		"if [ \"$1\" = \"--version\" ]; then echo 11.0.0; exit 0; fi\n" +
		"if [ \"$1\" = \"install\" ]; then\n" +
		"  i=0\n" +
		"  while [ $i -lt 40 ]; do\n" +
		"    echo 'npm error stack frame with a long diagnostic line: package resolution failed while fetching pnpm metadata from the configured registry' >&2\n" +
		"    i=$((i+1))\n" +
		"  done\n" +
		"  exit 1\n" +
		"fi\n" +
		"exit 1\n"
	if err := os.MkdirAll(prefixBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(npmPath, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	home := cfg.Home
	cfg.Env = func(string) string { return "" }
	cfg.Environ = func() []string {
		return []string{
			"HOME=" + home,
			"PATH=" + prefixBin,
			"MULTICA_NPM_BUNDLE=",
			"MULTICA_PNPM_BUNDLE=",
		}
	}
	report := repairHarnessDependencies(context.Background(), cfg, nil, []string{"pnpm"})
	if report.OK || report.Changed || len(report.Results) != 1 {
		t.Fatalf("long-error repair report = %+v", report)
	}
	result := report.Results[0]
	if result.OK || result.Changed {
		t.Fatalf("long-error repair result = %+v", result)
	}
	for _, want := range []string{"自动修复 pnpm 失败", "MULTICA_PNPM_BUNDLE", "~/.config/multica-web/env"} {
		if !strings.Contains(result.Detail, want) {
			t.Fatalf("long-error detail lost %q: %s", want, result.Detail)
		}
	}
	if len(result.Detail) <= 800 {
		t.Fatalf("long-error detail was unexpectedly truncated early (len=%d): %s", len(result.Detail), result.Detail)
	}
	if !strings.Contains(report.Message, "MULTICA_PNPM_BUNDLE") || !strings.Contains(report.Message, "~/.config/multica-web/env") {
		t.Fatalf("long-error top-level message lost fallback: %s", report.Message)
	}
}

func TestProbeHarnessDependencyPreservesCorepackHomeForCachedShim(t *testing.T) {
	env, cfg := newDependencyTestConfig(t)
	isolatedCorepack := filepath.Join(env.dir, "isolated-corepack-home")
	if err := os.MkdirAll(isolatedCorepack, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(isolatedCorepack, "pnpm-12.31.0.sha512"), []byte("cached"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Simulate a corepack pnpm shim: it succeeds only when HOME and the
	// isolated COREPACK_HOME are preserved so its cached binary can be found.
	pnpmPath := filepath.Join(harnessBinDir(cfg), "pnpm")
	if err := os.MkdirAll(filepath.Dir(pnpmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"if [ \"$1\" != \"--version\" ]; then exit 2; fi\n" +
		"if [ \"$HOME\" != " + shellSingleQuote(cfg.Home) + " ]; then echo missing-home >&2; exit 3; fi\n" +
		"if [ \"$COREPACK_HOME\" != " + shellSingleQuote(isolatedCorepack) + " ]; then echo 'Downloading the pnpm 12.31.0 binary for linux-x64...' >&2; exit 4; fi\n" +
		"if [ ! -f \"$COREPACK_HOME/pnpm-12.31.0.sha512\" ]; then echo cache-missing >&2; exit 5; fi\n" +
		"echo 12.31.0\nexit 0\n"
	if err := os.WriteFile(pnpmPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	emptyBin := filepath.Join(env.dir, "empty-bin")
	baseWithoutCorepack := []string{"HOME=" + cfg.Home, "PATH=" + emptyBin}

	missingCorepack := probeHarnessDependency(cfg, baseWithoutCorepack, "pnpm")
	if missingCorepack.Available || missingCorepack.State != harnessDepStateUnavailable || !strings.Contains(missingCorepack.Detail, "--version") {
		t.Fatalf("probe without COREPACK_HOME should fail like an uncached shim: %+v", missingCorepack)
	}
	baseWithCorepack := append(append([]string(nil), baseWithoutCorepack...), "COREPACK_HOME="+isolatedCorepack)
	probed := probeHarnessDependency(cfg, baseWithCorepack, "pnpm")
	if !probed.Available || probed.State != harnessDepStateOK || probed.Version != "12.31.0" {
		t.Fatalf("probe with COREPACK_HOME = %+v", probed)
	}

	// The default page/API path passes nil baseEnv and must read the server
	// environment (including COREPACK_HOME) when probing shims.
	home := cfg.Home
	cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + emptyBin, "COREPACK_HOME=" + isolatedCorepack}
	}
	found := false
	for _, view := range harnessDependencyViews(cfg, nil) {
		if view.Name != "pnpm" {
			continue
		}
		found = true
		if !view.Available || view.State != harnessDepStateOK || view.Version != "12.31.0" {
			t.Fatalf("dependency views pnpm probe = %+v", view)
		}
	}
	if !found {
		t.Fatal("dependency views did not include pnpm")
	}
}

func TestAdminServerTimeoutCoversDependencyRepair(t *testing.T) {
	httpServer := newAdminHTTPServer(http.NotFoundHandler())
	if httpServer.WriteTimeout <= harnessDependencyRepairTotalWait {
		t.Fatalf("admin WriteTimeout %v must exceed repair total wait %v", httpServer.WriteTimeout, harnessDependencyRepairTotalWait)
	}
	if httpServer.WriteTimeout < 5*time.Minute {
		t.Fatalf("admin WriteTimeout %v must cover the 5-minute version apply context", httpServer.WriteTimeout)
	}
	if harnessDependencyRepairResponseWait <= harnessDependencyRepairTotalWait {
		t.Fatalf("repair response wait %v must exceed repair total wait %v", harnessDependencyRepairResponseWait, harnessDependencyRepairTotalWait)
	}
	if harnessDependencyRepairResponseWait >= httpServer.WriteTimeout {
		t.Fatalf("repair response wait %v must stay below admin WriteTimeout %v", harnessDependencyRepairResponseWait, httpServer.WriteTimeout)
	}
}

func harnessDepsRepairRequest(t *testing.T, srv *Server, session *http.Cookie, csrf, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, srv.scheme()+"://127.0.0.1:18443/api/harness/deps/repair", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", srv.scheme()+"://127.0.0.1:18443")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if session != nil {
		req.AddCookie(session)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	data := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &data)
	}
	return rec, data
}

func TestHarnessDepsRepairEndpointAndPageCard(t *testing.T) {
	env, _ := setupHarnessTestEnv(t, map[string]string{"dsh": "0.3.0-rc.5", "codex": "1.0.0", "claude": "1.0.0"})
	cfg := dshProfileTestConfig(env, filepath.Join(env.cfg.Home, ".dsh"), "")
	cfg.RunCommand = nil
	cfg.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
	emptyBin := filepath.Join(env.dir, "empty-bin")
	if err := os.MkdirAll(emptyBin, 0o755); err != nil {
		t.Fatal(err)
	}
	home := cfg.Home
	cfg.Environ = func() []string {
		return []string{"HOME=" + home, "PATH=" + emptyBin}
	}
	writeDependencyTestScript(t, filepath.Join(cfg.HarnessDir, "bin", "node"), "24.0.0")
	writeDependencyBrokenScript(t, filepath.Join(cfg.HarnessDir, "bin", "npm"))
	writeDependencyBrokenScript(t, filepath.Join(cfg.HarnessDir, "bin", "pnpm"))
	writeDependencyTestBundle(t, filepath.Join(cfg.DataDir, "deps", "npm.tgz"), "npm", "11.8.0", "bin/npm-cli.js")
	writeDependencyTestBundle(t, filepath.Join(cfg.DataDir, "deps", "pnpm.tgz"), "pnpm", "10.34.10", "bin/pnpm.cjs")
	if err := os.MkdirAll(cfg.HarnessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	srv, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)

	page := performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if page.Code != http.StatusOK {
		t.Fatalf("GET /harness status = %d", page.Code)
	}
	for _, want := range []string{
		`data-harness-deps`, `data-harness-dep="node"`, `data-harness-dep="npm"`, `data-harness-dep="pnpm"`,
		`id="harness-deps-repair"`, "自动修复 npm / pnpm", `data-deps-pending="true"`,
		`data-deps-needs-repair="false"`, "加载中…",
		"MULTICA_NPM_BUNDLE", "MULTICA_PNPM_BUNDLE",
	} {
		if !strings.Contains(page.Body.String(), want) {
			t.Fatalf("harness page missing pending dependency UI %q", want)
		}
	}
	if strings.Contains(page.Body.String(), `data-deps-needs-repair="true"`) {
		t.Fatal("first paint must not classify pending dependencies as needing repair")
	}

	api := performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("GET /api/harness status = %d", api.Code)
	}
	apiBefore := map[string]any{}
	if err := json.Unmarshal(api.Body.Bytes(), &apiBefore); err != nil {
		t.Fatal(err)
	}
	beforeDeps, _ := apiBefore["dependencies"].([]any)
	beforeByName := map[string]map[string]any{}
	for _, raw := range beforeDeps {
		dep, _ := raw.(map[string]any)
		name, _ := dep["name"].(string)
		beforeByName[name] = dep
	}
	if len(beforeDeps) != 4 || beforeByName["npm"]["available"] != false || beforeByName["pnpm"]["available"] != false {
		t.Fatalf("API dependencies before repair = %+v", apiBefore["dependencies"])
	}

	if rec, _ := harnessDepsRepairRequest(t, srv, nil, "", `{}`); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated repair status = %d", rec.Code)
	}
	if rec, _ := harnessDepsRepairRequest(t, srv, session, "wrong", `{}`); rec.Code != http.StatusForbidden {
		t.Fatalf("bad csrf repair status = %d", rec.Code)
	}
	if rec, _ := harnessDepsRepairRequest(t, srv, session, csrf, `{"tools":["node"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unsupported tool status = %d", rec.Code)
	}

	rec, data := harnessDepsRepairRequest(t, srv, session, csrf, `{}`)
	if rec.Code != http.StatusOK || data["ok"] != true || data["changed"] != true {
		t.Fatalf("repair response = %d %+v", rec.Code, data)
	}
	results, _ := data["results"].([]any)
	if len(results) != 2 {
		t.Fatalf("repair results = %+v", data["results"])
	}
	for _, raw := range results {
		result, _ := raw.(map[string]any)
		if result["ok"] != true || result["strategy"] != "bundled" {
			t.Fatalf("repair result = %+v", result)
		}
	}
	deps, _ := data["dependencies"].([]any)
	if len(deps) != 4 {
		t.Fatalf("repair dependencies = %+v", data["dependencies"])
	}
	byName := map[string]map[string]any{}
	for _, raw := range deps {
		dep, _ := raw.(map[string]any)
		name, _ := dep["name"].(string)
		byName[name] = dep
	}
	for _, name := range []string{"npm", "pnpm"} {
		if byName[name]["available"] != true {
			t.Fatalf("repaired %s dependency = %+v", name, byName[name])
		}
	}

	page = performRequest(srv, http.MethodGet, "/harness", nil, nil, session)
	if !strings.Contains(page.Body.String(), `data-deps-pending="true"`) {
		t.Fatalf("harness shell should keep dependency probes out of first paint")
	}
	api = performRequest(srv, http.MethodGet, "/api/harness", nil, nil, session)
	if api.Code != http.StatusOK {
		t.Fatalf("GET /api/harness status = %d", api.Code)
	}
	apiData := map[string]any{}
	if err := json.Unmarshal(api.Body.Bytes(), &apiData); err != nil {
		t.Fatal(err)
	}
	deps, _ = apiData["dependencies"].([]any)
	if len(deps) != 4 {
		t.Fatalf("API dependencies = %+v", apiData["dependencies"])
	}
	afterByName := map[string]map[string]any{}
	for _, raw := range deps {
		dep, _ := raw.(map[string]any)
		name, _ := dep["name"].(string)
		afterByName[name] = dep
	}
	for _, name := range []string{"npm", "pnpm"} {
		if afterByName[name]["available"] != true {
			t.Fatalf("repair must invalidate cached dependency probe for %s: %+v", name, afterByName[name])
		}
	}
}
