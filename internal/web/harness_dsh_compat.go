package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	harnessDSHPluginPackage = "@multica-ai/dsh-runtime"
	harnessDSHProbeProfile  = "multica"
	harnessDSHProbeTimeout  = 10 * time.Second
	harnessProbeOutputLimit = 64 << 10
)

// ---- Semver range evaluation -------------------------------------------------
//
// DSH evaluates plugin requirements with semver.satisfies(version, range,
// { includePrerelease: true }) (own engines.dsh range decides alone). These
// helpers mirror that behavior so the Harness UI reports the same compatibility
// decision as the daemon's profile probe.

type parsedSemver struct {
	major, minor, patch int
	pre                 []string
	hasPre              bool
}

func parseSemverToken(raw string) (parsedSemver, bool) {
	var out parsedSemver
	v := normalizeHarnessVersion(raw)
	if v == "" {
		return out, false
	}
	if idx := strings.IndexByte(v, '+'); idx >= 0 {
		v = v[:idx]
	}
	pre := ""
	if idx := strings.IndexByte(v, '-'); idx >= 0 {
		pre = v[idx+1:]
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 1 || len(parts) > 3 {
		return out, false
	}
	nums := [3]int{}
	for i := 0; i < 3; i++ {
		if i >= len(parts) {
			nums[i] = 0
			continue
		}
		n, err := strconv.Atoi(parts[i])
		if err != nil || n < 0 {
			return out, false
		}
		nums[i] = n
	}
	out.major, out.minor, out.patch = nums[0], nums[1], nums[2]
	if pre != "" {
		if strings.ContainsAny(pre, " +") {
			return out, false
		}
		out.pre = strings.Split(pre, ".")
		for _, identifier := range out.pre {
			if identifier == "" {
				return out, false
			}
		}
		out.hasPre = true
	}
	return out, true
}

func parseSemverNumericIdentifier(raw string) (uint64, bool) {
	if raw == "" {
		return 0, false
	}
	for _, r := range raw {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	value, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

func compareSemverIdentifiers(left, right string) int {
	ln, lok := parseSemverNumericIdentifier(left)
	rn, rok := parseSemverNumericIdentifier(right)
	switch {
	case lok && rok:
		if ln < rn {
			return -1
		}
		if ln > rn {
			return 1
		}
		return 0
	case lok && !rok:
		return -1
	case !lok && rok:
		return 1
	default:
		return strings.Compare(left, right)
	}
}

func compareSemver(left, right parsedSemver) int {
	if left.major != right.major {
		if left.major < right.major {
			return -1
		}
		return 1
	}
	if left.minor != right.minor {
		if left.minor < right.minor {
			return -1
		}
		return 1
	}
	if left.patch != right.patch {
		if left.patch < right.patch {
			return -1
		}
		return 1
	}
	if !left.hasPre && !right.hasPre {
		return 0
	}
	if !left.hasPre {
		return 1
	}
	if !right.hasPre {
		return -1
	}
	count := len(left.pre)
	if len(right.pre) < count {
		count = len(right.pre)
	}
	for i := 0; i < count; i++ {
		if cmp := compareSemverIdentifiers(left.pre[i], right.pre[i]); cmp != 0 {
			return cmp
		}
	}
	switch {
	case len(left.pre) < len(right.pre):
		return -1
	case len(left.pre) > len(right.pre):
		return 1
	default:
		return 0
	}
}

type semverComparator struct {
	op  string
	ver parsedSemver
	any bool
}

func parseSemverComparators(alternative string) ([]semverComparator, bool) {
	alternative = strings.ReplaceAll(alternative, ",", " ")
	fields := strings.Fields(alternative)
	if len(fields) == 0 {
		return nil, false
	}
	out := make([]semverComparator, 0, len(fields))
	for i := 0; i < len(fields); i++ {
		token := fields[i]
		op := ""
		switch {
		case strings.HasPrefix(token, ">="):
			op, token = ">=", token[2:]
		case strings.HasPrefix(token, "<="):
			op, token = "<=", token[2:]
		case strings.HasPrefix(token, ">"):
			op, token = ">", token[1:]
		case strings.HasPrefix(token, "<"):
			op, token = "<", token[1:]
		case strings.HasPrefix(token, "="):
			op, token = "=", token[1:]
		case strings.HasPrefix(token, "^"):
			op, token = "^", token[1:]
		case strings.HasPrefix(token, "~"):
			op, token = "~", token[1:]
		}
		if token == "" {
			if op == "" || i+1 >= len(fields) {
				return nil, false
			}
			i++
			token = fields[i]
		}
		if token == "*" || strings.EqualFold(token, "x") {
			if op == "" {
				out = append(out, semverComparator{any: true})
				continue
			}
			return nil, false
		}
		parsed, ok := parseSemverToken(token)
		if !ok {
			return nil, false
		}
		out = append(out, semverComparator{op: op, ver: parsed})
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
}

func (c semverComparator) matches(version parsedSemver) bool {
	if c.any {
		return true
	}
	cmp := compareSemver(version, c.ver)
	switch c.op {
	case ">=":
		return cmp >= 0
	case ">":
		return cmp > 0
	case "<=":
		return cmp <= 0
	case "<":
		return cmp < 0
	case "=", "":
		return cmp == 0
	case "^":
		if cmp < 0 {
			return false
		}
		upper := c.ver
		upper.pre = nil
		upper.hasPre = false
		switch {
		case c.ver.major > 0:
			upper.major, upper.minor, upper.patch = c.ver.major+1, 0, 0
		case c.ver.minor > 0:
			upper.minor, upper.patch = c.ver.minor+1, 0
		default:
			upper.patch = c.ver.patch + 1
		}
		return compareSemver(version, upper) < 0
	case "~":
		if cmp < 0 {
			return false
		}
		upper := parsedSemver{major: c.ver.major, minor: c.ver.minor + 1}
		return compareSemver(version, upper) < 0
	}
	return false
}

func satisfiesHarnessSemverRange(version, rangeExpr string) bool {
	parsed, ok := parseSemverToken(version)
	if !ok {
		return false
	}
	rangeExpr = strings.TrimSpace(rangeExpr)
	if rangeExpr == "" || strings.Contains(rangeExpr, "workspace:") {
		return false
	}
	for _, alternative := range strings.Split(rangeExpr, "||") {
		comparators, ok := parseSemverComparators(alternative)
		if !ok {
			continue
		}
		matched := true
		for _, comparator := range comparators {
			if !comparator.matches(parsed) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// ---- DSH runtime plugin compatibility ---------------------------------------

type dshPluginManifest struct {
	Name     string
	Version  string
	DSHRange string
	Source   string
}

type HarnessCompatibilityView struct {
	Plugin            string `json:"plugin"`
	PluginVersion     string `json:"plugin_version,omitempty"`
	Requirement       string `json:"requirement,omitempty"`
	Source            string `json:"source,omitempty"`
	CurrentVersion    string `json:"current_version,omitempty"`
	CurrentCompatible bool   `json:"current_compatible"`
	Message           string `json:"message,omitempty"`
}

func (v *HarnessCompatibilityView) PluginLabel() string {
	if v == nil || strings.TrimSpace(v.Plugin) == "" {
		return ""
	}
	if strings.TrimSpace(v.PluginVersion) == "" {
		return v.Plugin
	}
	return v.Plugin + "@" + v.PluginVersion
}

func (v *HarnessCompatibilityView) CurrentIncompatible() bool {
	return v != nil && strings.TrimSpace(v.Requirement) != "" && strings.TrimSpace(v.CurrentVersion) != "" && !v.CurrentCompatible
}

func (v *HarnessCompatibilityView) SummaryText() string {
	if v == nil || strings.TrimSpace(v.Requirement) == "" {
		return "未检测到 Multica DSH 插件要求"
	}
	if strings.TrimSpace(v.CurrentVersion) == "" {
		return "要求 DSH 版本 " + v.Requirement
	}
	if v.CurrentCompatible {
		return "当前版本兼容"
	}
	return "当前版本不兼容"
}

func parseDSHPluginManifest(raw []byte, fallbackName, source string) (dshPluginManifest, bool) {
	var doc struct {
		Name    string         `json:"name"`
		Version string         `json:"version"`
		Engines map[string]any `json:"engines"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return dshPluginManifest{}, false
	}
	name := strings.TrimSpace(doc.Name)
	if name == "" {
		name = strings.TrimSpace(fallbackName)
	}
	if name == "" {
		return dshPluginManifest{}, false
	}
	requirement := ""
	if doc.Engines != nil {
		if value, ok := doc.Engines["dsh"].(string); ok {
			requirement = strings.TrimSpace(value)
		}
	}
	return dshPluginManifest{
		Name:     name,
		Version:  strings.TrimSpace(doc.Version),
		DSHRange: requirement,
		Source:   source,
	}, true
}

func dshProfileDirs(cfg Config) []string {
	seen := map[string]bool{}
	dirs := make([]string, 0, 4)
	addHome := func(home string) {
		home = strings.TrimSpace(home)
		if home == "" {
			return
		}
		dir := filepath.Join(home, "profiles", harnessDSHProbeProfile)
		clean := filepath.Clean(dir)
		if seen[clean] {
			return
		}
		seen[clean] = true
		dirs = append(dirs, clean)
	}
	addHome(cfg.Env("DSH_HOME"))
	addHome(environmentValue(cfg.Environ(), "DSH_HOME"))
	if strings.TrimSpace(cfg.Home) != "" {
		addHome(filepath.Join(cfg.Home, ".dsh"))
	}
	return dirs
}

func dshPluginManifestFromProfile(cfg Config) (dshPluginManifest, bool) {
	for _, profileDir := range dshProfileDirs(cfg) {
		candidates := []string{
			filepath.Join(profileDir, "node_modules", "@multica-ai", "dsh-runtime", "package.json"),
		}
		if matches, err := filepath.Glob(filepath.Join(profileDir, "node_modules", ".pnpm", "@multica-ai+dsh-runtime@*", "node_modules", "@multica-ai", "dsh-runtime", "package.json")); err == nil {
			candidates = append(candidates, matches...)
		}
		for _, candidate := range candidates {
			raw, err := cfg.ReadFile(candidate)
			if err != nil {
				continue
			}
			if manifest, ok := parseDSHPluginManifest(raw, harnessDSHPluginPackage, "profile"); ok && manifest.DSHRange != "" {
				return manifest, true
			}
		}
	}
	return dshPluginManifest{}, false
}

func readDSHBundleManifest(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	gzipReader, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	defer gzipReader.Close()
	tarReader := tar.NewReader(gzipReader)
	for {
		header, err := tarReader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		name := strings.TrimPrefix(filepath.ToSlash(header.Name), "./")
		if name != "package/package.json" {
			continue
		}
		return io.ReadAll(io.LimitReader(tarReader, 1<<20))
	}
	return nil, errors.New("bundle missing package/package.json")
}

func dshPluginManifestFromBundle(cfg Config) (dshPluginManifest, bool) {
	bundle := resolveDSHProfileBundle(cfg).Path
	if bundle == "" {
		return dshPluginManifest{}, false
	}
	raw, err := readDSHBundleManifest(bundle)
	if err != nil {
		return dshPluginManifest{}, false
	}
	manifest, ok := parseDSHPluginManifest(raw, harnessDSHPluginPackage, "bundle")
	if !ok || manifest.DSHRange == "" {
		return dshPluginManifest{}, false
	}
	return manifest, true
}

func dshPluginManifestInfo(cfg Config) (dshPluginManifest, bool) {
	if manifest, ok := dshPluginManifestFromProfile(cfg); ok {
		return manifest, true
	}
	return dshPluginManifestFromBundle(cfg)
}

func compatibilityMessage(view *HarnessCompatibilityView) string {
	if view == nil || strings.TrimSpace(view.Requirement) == "" {
		return ""
	}
	plugin := view.PluginLabel()
	if plugin == "" {
		plugin = "Multica DSH 插件"
	} else {
		plugin = "Multica DSH 插件 " + plugin
	}
	if strings.TrimSpace(view.CurrentVersion) == "" {
		return plugin + " 要求 DSH 版本 " + view.Requirement + "。"
	}
	if !view.CurrentCompatible {
		return "当前 DSH " + view.CurrentVersion + " 与 " + plugin + " 不兼容（插件要求 DSH 版本 " + view.Requirement + "），daemon 不会注册 DSH 运行时。"
	}
	return plugin + " 要求 DSH 版本 " + view.Requirement + "，当前版本兼容。"
}

func dshCompatibilityFor(cfg Config, currentVersion string) *HarnessCompatibilityView {
	cfg = cfg.withDefaults()
	manifest, ok := dshPluginManifestInfo(cfg)
	if !ok || strings.TrimSpace(manifest.DSHRange) == "" {
		return nil
	}
	view := &HarnessCompatibilityView{
		Plugin:        manifest.Name,
		PluginVersion: manifest.Version,
		Requirement:   manifest.DSHRange,
		Source:        manifest.Source,
	}
	if version := normalizeHarnessVersion(currentVersion); version != "" {
		view.CurrentVersion = version
		view.CurrentCompatible = satisfiesHarnessSemverRange(version, view.Requirement)
	}
	view.Message = compatibilityMessage(view)
	return view
}

// ---- DSH profile probe -------------------------------------------------------

type harnessProfileProbeResult struct {
	OK            bool
	TimedOut      bool
	Detail        string
	PluginVersion string
}

// Test seam for the runtime profile probe. Production uses the DSH CLI.
var runHarnessProfileProbe = defaultHarnessProfileProbe

type boundedProbeBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedProbeBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < b.max {
		remaining := b.max - b.buf.Len()
		if len(p) > remaining {
			b.buf.Write(p[:remaining])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func harnessProbeEnvironment(cfg Config, baseEnv []string) []string {
	cfg = cfg.withDefaults()
	home := strings.TrimSpace(environmentValue(baseEnv, "HOME"))
	if home == "" {
		home = cfg.Home
	}
	pathValue := harnessPathForDefaults(cfg, baseEnv)
	out := []string{
		"HOME=" + home,
		"PATH=" + pathValue,
		"LC_ALL=C",
		"LANG=C",
		"COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
	}
	corepackHome := strings.TrimSpace(environmentValue(baseEnv, "COREPACK_HOME"))
	if corepackHome == "" {
		corepackHome = strings.TrimSpace(cfg.Env("COREPACK_HOME"))
	}
	if corepackHome == "" {
		corepackHome = strings.TrimSpace(environmentValue(cfg.Environ(), "COREPACK_HOME"))
	}
	if corepackHome != "" {
		out = append(out, "COREPACK_HOME="+corepackHome)
	}
	dshHome := strings.TrimSpace(environmentValue(baseEnv, "DSH_HOME"))
	if dshHome == "" {
		dshHome = strings.TrimSpace(cfg.Env("DSH_HOME"))
	}
	if dshHome != "" {
		out = append(out, "DSH_HOME="+dshHome)
	}
	return out
}

func parseDSHProbeOutput(raw string) (string, bool) {
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var message struct {
			Type          string `json:"type"`
			Runtime       string `json:"runtime"`
			PluginVersion string `json:"plugin_version"`
		}
		if json.Unmarshal([]byte(line), &message) != nil {
			continue
		}
		if message.Type != "probe" {
			continue
		}
		if message.Runtime != "" && message.Runtime != "dsh" {
			continue
		}
		return message.PluginVersion, true
	}
	return "", false
}

func truncateProbeDetail(text string) string {
	if len(text) > 300 {
		return text[:300] + "…"
	}
	return text
}

func extractDSHProbeFailureDetail(stderr, stdout string) string {
	for _, source := range []string{stderr, stdout} {
		for _, line := range strings.Split(source, "\n") {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" {
				continue
			}
			lower := strings.ToLower(trimmed)
			if strings.Contains(lower, "incompatible with dsh") || strings.Contains(trimmed, "skipping profile bundle") {
				return truncateProbeDetail(redactHarnessError(trimmed))
			}
			if strings.Contains(lower, "profile \"multica\" does not exist") || (strings.Contains(lower, "profile") && strings.Contains(lower, "does not exist")) {
				return truncateProbeDetail("缺少 DSH profile：需要先在 multica profile 安装 " + harnessDSHPluginPackage + " bundle")
			}
		}
	}
	for _, line := range strings.Split(stderr, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "at ") || strings.HasPrefix(trimmed, "dsh: warning") ||
			strings.HasPrefix(trimmed, "file://") || strings.HasPrefix(trimmed, "Error:") && strings.Contains(trimmed, "at ") {
			continue
		}
		return truncateProbeDetail(redactHarnessError(trimmed))
	}
	return ""
}

func defaultHarnessProfileProbe(ctx context.Context, cfg Config, binPath string, baseEnv []string) harnessProfileProbeResult {
	if strings.TrimSpace(binPath) == "" {
		return harnessProfileProbeResult{Detail: "DSH 可执行文件不存在"}
	}
	cmd := exec.CommandContext(ctx, binPath, "--profile", harnessDSHProbeProfile, "--probe")
	cmd.Env = harnessProbeEnvironment(cfg, baseEnv)
	stdout := &boundedProbeBuffer{max: harnessProbeOutputLimit}
	stderr := &boundedProbeBuffer{max: harnessProbeOutputLimit}
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	runErr := cmd.Run()
	detail := extractDSHProbeFailureDetail(stderr.buf.String(), stdout.buf.String())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if detail == "" {
			detail = "DSH profile 探测超时（--profile multica --probe 未在时限内返回）"
		}
		return harnessProfileProbeResult{TimedOut: true, Detail: detail}
	}
	if ctx.Err() != nil {
		if detail == "" {
			detail = "DSH profile 探测已取消"
		}
		return harnessProfileProbeResult{Detail: detail}
	}
	if runErr != nil {
		if detail == "" {
			detail = redactHarnessError(runErr.Error())
		}
		return harnessProfileProbeResult{Detail: detail}
	}
	if pluginVersion, ok := parseDSHProbeOutput(stdout.buf.String()); ok {
		return harnessProfileProbeResult{OK: true, PluginVersion: pluginVersion}
	}
	if detail == "" {
		detail = "DSH profile 未返回 probe 结果"
	}
	return harnessProfileProbeResult{Detail: detail}
}

func verifyHarnessDSHProfileForTarget(cfg Config, tool HarnessTool, target, binPath string) (string, error) {
	if tool.ID != "dsh" {
		return "", nil
	}
	compat := dshCompatibilityFor(cfg, target)
	if compat != nil && compat.CurrentIncompatible() {
		plugin := compat.PluginLabel()
		if plugin == "" {
			plugin = "Multica DSH 插件"
		}
		return "", fmt.Errorf("目标版本 %s 与当前 Multica DSH 插件 %s 不兼容：插件要求 DSH 版本 %s", target, plugin, compat.Requirement)
	}
	// Profile installation may take longer than the probe timeout, so repair
	// the profile first and only then start the probe deadline.
	installedProfile, profileErr := ensureDSHProfileReady(context.Background(), cfg, binPath, nil)
	if profileErr != nil {
		return "", profileErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), harnessDSHProbeTimeout)
	defer cancel()
	result := runHarnessProfileProbe(ctx, cfg, binPath, nil)
	if !result.OK {
		detail := strings.TrimSpace(result.Detail)
		if detail == "" {
			detail = "未返回 probe 结果"
		}
		return "", fmt.Errorf("DSH profile 探测失败（--profile multica --probe）：%s", detail)
	}
	detail := "DSH profile 兼容性探测通过"
	if installedProfile {
		detail = "已自动安装 DSH profile bundle（" + harnessDSHPluginPackage + "）；" + detail
	}
	if compat != nil && compat.PluginLabel() != "" {
		detail += "（" + compat.PluginLabel() + "）"
	}
	return detail, nil
}
