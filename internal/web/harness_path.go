package web

import (
	"os"
	"path/filepath"
	"strings"
)

const harnessDefaultSystemPATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// buildHarnessPATH puts the managed Harness bin directory first while keeping
// the host's existing PATH order after it. Missing common user/npm prefixes and
// the base system directories are appended only when they are not already
// present, so a host's custom ordering is never overwritten.
func buildHarnessPATH(harnessBin, basePATH string, extras ...string) string {
	parts := make([]string, 0, 8+len(extras))
	seen := make(map[string]bool)
	add := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" || seen[entry] {
			return
		}
		seen[entry] = true
		parts = append(parts, entry)
	}
	add(harnessBin)
	for _, entry := range filepath.SplitList(basePATH) {
		add(entry)
	}
	for _, entry := range extras {
		add(entry)
	}
	for _, entry := range filepath.SplitList(harnessDefaultSystemPATH) {
		add(entry)
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func harnessDirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

func harnessCommonBinExtras(home string, env []string) []string {
	extras := make([]string, 0, 4)
	if strings.TrimSpace(home) != "" {
		extras = append(extras, filepath.Join(home, ".local", "bin"))
		npmGlobal := filepath.Join(home, ".npm-global", "bin")
		if harnessDirExists(npmGlobal) {
			extras = append(extras, npmGlobal)
		}
	}
	for _, name := range []string{"NPM_CONFIG_PREFIX", "npm_config_prefix"} {
		prefix := strings.TrimSpace(environmentValue(env, name))
		if prefix == "" {
			continue
		}
		bin := filepath.Join(prefix, "bin")
		if harnessDirExists(bin) {
			extras = append(extras, bin)
		}
	}
	return extras
}

// harnessPathForConfig returns the PATH shared by daemon children, systemd
// units, wrappers and Web-side probes. It deliberately uses the already
// resolved Config fields so it can be called while Config.withDefaults is
// still building the default RunCommand.
func harnessPathForDefaults(cfg Config, env []string) string {
	if env == nil && cfg.Environ != nil {
		env = cfg.Environ()
	}
	base := environmentValue(env, "PATH")
	// Do not call harnessBinDir here: it normalizes Config, which would recurse
	// back into the default RunCommand while withDefaults is building it.
	harnessBin := filepath.Join(cfg.HarnessDir, "bin")
	return buildHarnessPATH(harnessBin, base, harnessCommonBinExtras(cfg.Home, env)...)
}

func harnessPathForConfig(cfg Config, env []string) string {
	cfg = cfg.withDefaults()
	return harnessPathForDefaults(cfg, env)
}

// harnessLookPath resolves a helper binary (node/pnpm) with the shared Harness
// PATH first and falls back to the configured LookPath for test seams.
func harnessLookPath(cfg Config, name string) string {
	return harnessLookPathForEnv(cfg, nil, name)
}

// harnessLookPathForEnv is harnessLookPath for an explicit child environment.
// Profile bundle installation builds its PATH from baseEnv, so its pnpm
// precheck must resolve against that same PATH.
func harnessLookPathForEnv(cfg Config, baseEnv []string, name string) string {
	cfg = cfg.withDefaults()
	env := []string{"PATH=" + harnessPathForDefaults(cfg, baseEnv)}
	if resolved, err := findRealTool(name, env, cfg.LookPath, ""); err == nil {
		return resolved
	}
	return ""
}

// harnessManagedClaudePath returns the absolute managed Claude launcher only
// when the Web-managed link exists. Native installs without a managed Claude
// intentionally keep MULTICA_CLAUDE_PATH unset so daemon discovery can keep
// using the host's existing claude.
func harnessManagedClaudePath(cfg Config) string {
	cfg = cfg.withDefaults()
	link := harnessLinkPath(cfg, "claude")
	info, err := os.Stat(link)
	if err != nil || info.IsDir() {
		return ""
	}
	abs, err := filepath.Abs(link)
	if err != nil {
		return link
	}
	return abs
}

// withHarnessEnvironment rebuilds PATH and injects MULTICA_CLAUDE_PATH when a
// managed Claude exists. Any inherited MULTICA_CLAUDE_PATH is stripped first
// so a stale host override cannot win over the managed Harness entry.
func withHarnessEnvironment(cfg Config, env []string) []string {
	cfg = cfg.withDefaults()
	pathValue := harnessPathForDefaults(cfg, env)
	out := filterEnvironment(env, map[string]bool{
		"PATH":                true,
		"MULTICA_CLAUDE_PATH": true,
	})
	out = append(out, "PATH="+pathValue)
	if claude := harnessManagedClaudePath(cfg); claude != "" {
		out = append(out, "MULTICA_CLAUDE_PATH="+claude)
	}
	return out
}

// harnessBinForWrapperEnv resolves the managed bin directory for a wrapper
// process. It only adds the standard per-user location when it exists (or when
// MULTICA_HARNESS_DIR explicitly points at one), keeping wrapper tests hermetic.
func harnessBinForWrapperEnv(env []string) string {
	if dir := strings.TrimSpace(environmentValue(env, "MULTICA_HARNESS_DIR")); dir != "" {
		return filepath.Join(dir, "bin")
	}
	home := strings.TrimSpace(environmentValue(env, "HOME"))
	if home == "" {
		return ""
	}
	bin := filepath.Join(home, ".local", "share", "multica-harness", "bin")
	if !harnessDirExists(bin) {
		return ""
	}
	return bin
}

func wrapperCommonBinExtras(env []string) []string {
	home := strings.TrimSpace(environmentValue(env, "HOME"))
	if home == "" {
		return nil
	}
	extras := make([]string, 0, 4)
	localBin := filepath.Join(home, ".local", "bin")
	if harnessDirExists(localBin) {
		extras = append(extras, localBin)
	}
	npmGlobal := filepath.Join(home, ".npm-global", "bin")
	if harnessDirExists(npmGlobal) {
		extras = append(extras, npmGlobal)
	}
	for _, name := range []string{"NPM_CONFIG_PREFIX", "npm_config_prefix"} {
		prefix := strings.TrimSpace(environmentValue(env, name))
		if prefix == "" {
			continue
		}
		bin := filepath.Join(prefix, "bin")
		if harnessDirExists(bin) {
			extras = append(extras, bin)
		}
	}
	return extras
}

// normalizeWrapperEnvironment applies the same PATH precedence to task
// wrappers that the daemon receives, so a wrapper always prefers the managed
// Harness tools over a host npm-global copy of codex/dsh.
func normalizeWrapperEnvironment(env []string) []string {
	base := environmentValue(env, "PATH")
	pathValue := buildHarnessPATH(harnessBinForWrapperEnv(env), base, wrapperCommonBinExtras(env)...)
	out := filterEnvironment(env, map[string]bool{"PATH": true})
	out = append(out, "PATH="+pathValue)
	return out
}
