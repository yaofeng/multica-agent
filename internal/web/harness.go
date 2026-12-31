package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"
)

// HarnessTool describes one managed coding CLI. Package names are fixed on
// purpose: version management only ever queries/installs these three packages.
type HarnessTool struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Package string `json:"package"`
	Wrapper string `json:"wrapper,omitempty"`
	Direct  bool   `json:"direct,omitempty"`
}

var HarnessTools = []HarnessTool{
	{ID: "dsh", Name: "DSH", Package: "@deepseek-ai/dsh", Wrapper: "multica-dsh-wrapper"},
	{ID: "codex", Name: "Codex", Package: "@openai/codex", Wrapper: "multica-codex-wrapper"},
	{ID: "claude", Name: "Claude Code", Package: "@anthropic-ai/claude-code", Direct: true},
}

func harnessToolByID(id string) (HarnessTool, bool) {
	for _, tool := range HarnessTools {
		if tool.ID == id {
			return tool, true
		}
	}
	return HarnessTool{}, false
}

type harnessSelection struct {
	Version   int               `json:"version"`
	Initial   map[string]string `json:"initial,omitempty"`
	Current   map[string]string `json:"current,omitempty"`
	Previous  map[string]string `json:"previous,omitempty"`
	UpdatedAt string            `json:"updated_at,omitempty"`
}

func emptyHarnessSelection() harnessSelection {
	return harnessSelection{
		Version:  1,
		Initial:  map[string]string{},
		Current:  map[string]string{},
		Previous: map[string]string{},
	}
}

// ensureHarnessSelectionMaps keeps any already-read selection data after a
// non-fatal refresh error and only fills in missing maps.
func ensureHarnessSelectionMaps(selection harnessSelection) harnessSelection {
	if selection.Initial == nil {
		selection.Initial = map[string]string{}
	}
	if selection.Current == nil {
		selection.Current = map[string]string{}
	}
	if selection.Previous == nil {
		selection.Previous = map[string]string{}
	}
	return selection
}

func harnessRoot(cfg Config) string {
	cfg = cfg.withDefaults()
	return cfg.HarnessDir
}

func harnessSelectionPath(cfg Config) string {
	return filepath.Join(harnessRoot(cfg), "selection.json")
}

func harnessVersionDir(cfg Config, tool, version string) string {
	return filepath.Join(harnessRoot(cfg), "versions", tool, version)
}

func harnessBinDir(cfg Config) string {
	return filepath.Join(harnessRoot(cfg), "bin")
}

func harnessToolBin(cfg Config, tool, version string) string {
	return filepath.Join(harnessVersionDir(cfg, tool, version), "bin", tool)
}

func harnessLinkPath(cfg Config, tool string) string {
	return filepath.Join(harnessBinDir(cfg), tool)
}

func harnessVersionMarker(versionDir string) string {
	return filepath.Join(versionDir, ".multica-harness-version")
}

func readHarnessSelection(cfg Config) (harnessSelection, error) {
	raw, err := os.ReadFile(harnessSelectionPath(cfg))
	if errors.Is(err, os.ErrNotExist) {
		return emptyHarnessSelection(), nil
	}
	if err != nil {
		return emptyHarnessSelection(), err
	}
	selection := emptyHarnessSelection()
	if err := json.Unmarshal(raw, &selection); err != nil {
		return emptyHarnessSelection(), err
	}
	if selection.Initial == nil {
		selection.Initial = map[string]string{}
	}
	if selection.Current == nil {
		selection.Current = map[string]string{}
	}
	if selection.Previous == nil {
		selection.Previous = map[string]string{}
	}
	return selection, nil
}

func writeHarnessSelection(cfg Config, selection harnessSelection) error {
	if selection.Initial == nil {
		selection.Initial = map[string]string{}
	}
	if selection.Current == nil {
		selection.Current = map[string]string{}
	}
	if selection.Previous == nil {
		selection.Previous = map[string]string{}
	}
	selection.Version = 1
	selection.UpdatedAt = cfg.Now().UTC().Format(time.RFC3339Nano)
	raw, err := json.MarshalIndent(selection, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(harnessRoot(cfg), 0o755); err != nil {
		return err
	}
	return writeFileAtomic(harnessSelectionPath(cfg), append(raw, '\n'), 0o644)
}

func normalizeHarnessVersion(raw string) string {
	v := strings.TrimSpace(raw)
	v = strings.TrimPrefix(v, "v")
	v = strings.TrimPrefix(v, "V")
	return v
}

// extractHarnessVersion picks the first semver-like token from --version output.
func extractHarnessVersion(raw string) string {
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ' ' || r == '\n' || r == '\r' || r == '\t' || r == ',' || r == '(' || r == ')'
	})
	for _, field := range fields {
		v := normalizeHarnessVersion(field)
		if len(v) < 3 || v[0] < '0' || v[0] > '9' {
			continue
		}
		if strings.Count(v, ".") < 1 {
			continue
		}
		valid := true
		for _, r := range v {
			if (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && r != '.' && r != '-' && r != '+' {
				valid = false
				break
			}
		}
		if valid {
			return v
		}
	}
	return ""
}

func contextWithHarnessTimeout(cfg Config) (context.Context, context.CancelFunc) {
	timeout := cfg.HarnessHTTPClientTimeout()
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return context.WithTimeout(context.Background(), timeout)
}

func (c Config) HarnessHTTPClientTimeout() time.Duration {
	if c.HarnessHTTPClient != nil && c.HarnessHTTPClient.Timeout > 0 {
		return c.HarnessHTTPClient.Timeout
	}
	return DefaultHarnessTimeout
}

func probeHarnessVersion(cfg Config, tool, path string) (string, error) {
	ctx, cancel := contextWithHarnessTimeout(cfg)
	defer cancel()
	output, err := cfg.RunCommand(ctx, path, "--version")
	if err != nil {
		return "", err
	}
	version := extractHarnessVersion(string(output))
	if version == "" {
		return "", fmt.Errorf("无法解析 %s 的版本输出", tool)
	}
	return version, nil
}

func readHarnessVersionFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return normalizeHarnessVersion(string(raw))
}

func detectHarnessVersion(cfg Config, tool, versionDir string) string {
	if version := readHarnessVersionFile(harnessVersionMarker(versionDir)); version != "" {
		return version
	}
	bin := filepath.Join(versionDir, "bin", tool)
	if info, err := os.Stat(bin); err == nil && !info.IsDir() {
		if version, err := probeHarnessVersion(cfg, tool, bin); err == nil {
			return version
		}
	}
	return ""
}

// harnessImageVersionLocal reads the preinstalled version marker without ever
// executing a subprocess. The first paint must stay fast and side-effect free;
// a missing marker is resolved later by the cached probe path.
func harnessImageVersionLocal(cfg Config, tool string) string {
	imageDir := cfg.withDefaults().HarnessImageDir
	return readHarnessVersionFile(filepath.Join(imageDir, tool+".version"))
}

func harnessImageVersionNeedsProbe(cfg Config, tool string) bool {
	cfg = cfg.withDefaults()
	if harnessImageVersionLocal(cfg, tool) != "" {
		return false
	}
	bin := filepath.Join(cfg.HarnessImageDir, "bin", tool)
	info, err := os.Stat(bin)
	return err == nil && !info.IsDir()
}

func harnessImageVersion(cfg Config, tool string) string {
	if version := harnessImageVersionLocal(cfg, tool); version != "" {
		return version
	}
	imageDir := cfg.withDefaults().HarnessImageDir
	bin := filepath.Join(imageDir, "bin", tool)
	if info, err := os.Stat(bin); err == nil && !info.IsDir() {
		if version, err := probeHarnessVersion(cfg, tool, bin); err == nil {
			return version
		}
	}
	return ""
}

// ensureHarnessInitialized prepares the writable user-level harness tree from
// the immutable image initial prefix. It is idempotent and never overwrites a
// persisted selection or an installed user version.
func ensureHarnessInitialized(cfg Config) (harnessSelection, error) {
	return ensureHarnessInitializedWith(cfg, harnessImageVersion)
}

// ensureHarnessInitializedLocal uses only local version markers and never runs
// a subprocess probe. The Harness page skeleton uses it for first paint.
func ensureHarnessInitializedLocal(cfg Config) (harnessSelection, error) {
	return ensureHarnessInitializedWith(cfg, harnessImageVersionLocal)
}

func ensureHarnessInitializedWith(cfg Config, resolveImageVersion func(Config, string) string) (harnessSelection, error) {
	cfg = cfg.withDefaults()
	if err := os.MkdirAll(harnessBinDir(cfg), 0o755); err != nil {
		return harnessSelection{}, err
	}
	if err := os.MkdirAll(filepath.Join(harnessRoot(cfg), "versions"), 0o755); err != nil {
		return harnessSelection{}, err
	}
	selection, err := readHarnessSelection(cfg)
	if err != nil {
		// A corrupt selection must not destroy installed versions; treat as
		// fresh and rewrite it from the image initial version.
		selection = emptyHarnessSelection()
	}
	resolvedInitial := make(map[string]string, len(HarnessTools))
	var resolveMu sync.Mutex
	var resolveWG sync.WaitGroup
	for _, tool := range HarnessTools {
		toolID := tool.ID
		if toolID != "" && selection.Initial[toolID] != "" {
			continue
		}
		resolveWG.Add(1)
		go func() {
			defer resolveWG.Done()
			version := resolveImageVersion(cfg, toolID)
			resolveMu.Lock()
			resolvedInitial[toolID] = version
			resolveMu.Unlock()
		}()
	}
	resolveWG.Wait()
	changed := false
	imageDir := cfg.HarnessImageDir
	imageBinDir := filepath.Join(imageDir, "bin")
	for _, tool := range HarnessTools {
		toolID := tool.ID
		initialVersion := selection.Initial[toolID]
		if initialVersion == "" {
			initialVersion = resolvedInitial[toolID]
		}
		if initialVersion != "" && selection.Initial[toolID] != initialVersion {
			selection.Initial[toolID] = initialVersion
			changed = true
		}
		// Seed the initial version directory as a lightweight link to the
		// immutable image prefix (offline restorable even after upgrades).
		if initialVersion != "" {
			versionDir := harnessVersionDir(cfg, toolID, initialVersion)
			binPath := filepath.Join(versionDir, "bin", toolID)
			imageBin := filepath.Join(imageBinDir, toolID)
			if _, statErr := os.Stat(binPath); errors.Is(statErr, os.ErrNotExist) {
				if info, imgErr := os.Stat(imageBin); imgErr == nil && !info.IsDir() {
					if mkErr := os.MkdirAll(filepath.Dir(binPath), 0o755); mkErr == nil {
						_ = os.Remove(binPath)
						target := imageBin
						if abs, absErr := filepath.Abs(imageBin); absErr == nil {
							target = abs
						}
						if symErr := os.Symlink(target, binPath); symErr == nil {
							_ = os.WriteFile(harnessVersionMarker(versionDir), []byte(initialVersion+"\n"), 0o644)
							changed = true
						}
					}
				}
			}
		}
		if selection.Current[toolID] == "" && initialVersion != "" {
			selection.Current[toolID] = initialVersion
			changed = true
		}
	}
	if changed || !fileExists(harnessSelectionPath(cfg)) {
		if err := writeHarnessSelection(cfg, selection); err != nil {
			return selection, err
		}
	}
	if err := syncHarnessBinLinks(cfg, selection); err != nil {
		return selection, err
	}
	return selection, nil
}

var harnessBinLinksMu sync.Mutex

func syncHarnessBinLinks(cfg Config, selection harnessSelection) error {
	// Serialize symlink replacement within the process and use a unique temp
	// name per call. Concurrent version switches and page/API loads can invoke
	// this at the same time; a shared ".tmp" name made the rename race and
	// fail, which used to clear the whole selection fallback.
	harnessBinLinksMu.Lock()
	defer harnessBinLinksMu.Unlock()

	if err := os.MkdirAll(harnessBinDir(cfg), 0o755); err != nil {
		return err
	}
	for _, tool := range HarnessTools {
		toolID := tool.ID
		version := selection.Current[toolID]
		link := harnessLinkPath(cfg, toolID)
		if version == "" {
			continue
		}
		binPath := harnessToolBin(cfg, toolID, version)
		if info, err := os.Stat(binPath); err != nil || info.IsDir() {
			// Fall back to initial version if the selected one disappeared.
			if initial := selection.Initial[toolID]; initial != "" && initial != version {
				alt := harnessToolBin(cfg, toolID, initial)
				if info2, err2 := os.Stat(alt); err2 == nil && !info2.IsDir() {
					version = initial
					binPath = alt
				}
			}
		}
		target := filepath.Join("..", "versions", toolID, version, "bin", toolID)
		tmp := fmt.Sprintf("%s.tmp.%d.%d", link, os.Getpid(), time.Now().UnixNano())
		if err := os.Symlink(target, tmp); err != nil {
			return err
		}
		if err := os.Rename(tmp, link); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// ---- Harness page view -----------------------------------------------------

type HarnessConfigSummary struct {
	ManagedModels int    `json:"managed_models"`
	MCPCount      int    `json:"mcp_count"`
	DefaultModel  string `json:"default_model,omitempty"`
	Gateway       string `json:"gateway,omitempty"`
	KeyStatus     string `json:"key_status,omitempty"`
	LastRestore   string `json:"last_restore,omitempty"`
}

type HarnessFileView struct {
	Path    string `json:"path"`
	Display string `json:"display"`
	Exists  bool   `json:"exists"`
	Missing bool   `json:"missing,omitempty"`
	Note    string `json:"note,omitempty"`
}

type HarnessVersionView struct {
	Version           string `json:"version"`
	Latest            bool   `json:"latest,omitempty"`
	Current           bool   `json:"current,omitempty"`
	Previous          bool   `json:"previous,omitempty"`
	Available         bool   `json:"available,omitempty"`
	Initial           bool   `json:"initial,omitempty"`
	Compatible        *bool  `json:"compatible,omitempty"`
	CompatibilityNote string `json:"compatibility_note,omitempty"`
}

type HarnessToolView struct {
	ID              string                    `json:"id"`
	Name            string                    `json:"name"`
	Package         string                    `json:"package"`
	InstallSource   string                    `json:"install_source"`
	InitialVersion  string                    `json:"initial_version,omitempty"`
	CurrentVersion  string                    `json:"current_version,omitempty"`
	LatestVersion   string                    `json:"latest_version,omitempty"`
	PreviousVersion string                    `json:"previous_version,omitempty"`
	Executable      bool                      `json:"executable"`
	ExecutableText  string                    `json:"executable_text"`
	Direct          bool                      `json:"direct,omitempty"`
	CLIPath         string                    `json:"cli_path"`
	CLIDisplay      string                    `json:"cli_display"`
	TaskEntry       string                    `json:"task_entry"`
	TaskEntryText   string                    `json:"task_entry_text"`
	Compatibility   *HarnessCompatibilityView `json:"compatibility,omitempty"`
	DSHProfile      *HarnessDSHProfileView    `json:"dsh_profile,omitempty"`
	DaemonRuntime   HarnessDaemonRuntimeView  `json:"daemon_runtime"`
	Files           []HarnessFileView         `json:"files"`
	Summary         HarnessConfigSummary      `json:"summary"`
	MissingFiles    []string                  `json:"missing_files,omitempty"`
	LatestKnown     bool                      `json:"latest_known"`
	RegistryError   string                    `json:"registry_error,omitempty"`
	VersionPending  bool                      `json:"version_pending,omitempty"`
	Versions        []HarnessVersionView      `json:"versions,omitempty"`
	Dependencies    []HarnessDependencyView   `json:"dependencies,omitempty"`
}

// Template helpers keep presentation labels derived from the same view data
// without altering the JSON API fields.
func (v HarnessToolView) Prerelease() bool {
	return isPrereleaseVersion(v.CurrentVersion) || isPrereleaseVersion(v.LatestVersion) || isPrereleaseVersion(v.InitialVersion)
}

func (v HarnessToolView) ExecutableTone() string {
	if v.Executable {
		return "ok"
	}
	if v.ExecutableText == "未安装" {
		return "muted"
	}
	return "warn"
}

func (v HarnessToolView) InstallSubtitle() string {
	if v.InstallSource == "用户安装" {
		return "用户安装 · npm"
	}
	if v.Prerelease() {
		return v.InstallSource + " · 预发布"
	}
	return v.InstallSource
}

func (v HarnessToolView) SummaryStatus() string {
	if v.ID == "claude" {
		if v.Summary.KeyStatus == "文件凭据已写入" {
			return "需手动同步"
		}
		return "未同步"
	}
	if v.Summary.KeyStatus == "任务密钥可用" {
		return "已恢复"
	}
	return "未同步"
}

func (v HarnessToolView) SummaryTone() string {
	if v.ID == "claude" {
		if v.Summary.KeyStatus == "文件凭据已写入" {
			return "warn"
		}
		return "muted"
	}
	if v.Summary.KeyStatus == "任务密钥可用" {
		return "ok"
	}
	return "muted"
}

func (v HarnessToolView) KeyLabel() string {
	if v.ID == "claude" {
		if v.Summary.KeyStatus == "文件凭据已写入" {
			return "已写入"
		}
		return "未写入"
	}
	switch v.Summary.KeyStatus {
	case "任务密钥可用":
		return "可用"
	case "任务密钥不可用":
		return "不可用"
	default:
		return "未知"
	}
}

func (v HarnessToolView) KeyTone() string {
	if v.ID == "claude" {
		if v.Summary.KeyStatus == "文件凭据已写入" {
			return "warn"
		}
		return "muted"
	}
	switch v.Summary.KeyStatus {
	case "任务密钥可用":
		return "ok"
	case "任务密钥不可用":
		return "warn"
	default:
		return "muted"
	}
}

type HarnessStartupItem struct {
	Tool   string `json:"tool"`
	Label  string `json:"label"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
	Tone   string `json:"tone,omitempty"`
}

// TaskEntryDisplay renders the wrapper or direct launcher path compactly for
// the card and detail drawer while the JSON API keeps the canonical path.
func (v HarnessToolView) TaskEntryDisplay() string {
	text := v.TaskEntryText
	for _, suffix := range []string{" · 已就绪", " · 未找到", " · 直接调用"} {
		text = strings.TrimSuffix(text, suffix)
	}
	if text == "" {
		return v.TaskEntry
	}
	return text
}

type HarnessStartupRecord struct {
	At          string               `json:"at,omitempty"`
	Trigger     string               `json:"trigger,omitempty"`
	TriggerText string               `json:"trigger_text,omitempty"`
	Mode        string               `json:"mode,omitempty"`
	Status      string               `json:"status,omitempty"`
	Label       string               `json:"label,omitempty"`
	Tone        string               `json:"tone,omitempty"`
	Summary     string               `json:"summary,omitempty"`
	Items       []HarnessStartupItem `json:"items,omitempty"`
}

// BannerTitle returns the single-line banner heading. Older records may only
// have TriggerText populated, so keep that as the fallback.
func (v *HarnessStartupRecord) BannerTitle() string {
	if v == nil {
		return ""
	}
	if title := strings.TrimSpace(v.Label); title != "" {
		return title
	}
	return strings.TrimSpace(v.TriggerText)
}

// BannerSummary omits copy that repeats the title so the banner never renders
// the same sentence twice (legacy startup records stored the summary equal to
// the label).
func (v *HarnessStartupRecord) BannerSummary() string {
	if v == nil {
		return ""
	}
	summary := strings.TrimSpace(v.Summary)
	if summary == "" || summary == v.BannerTitle() {
		return ""
	}
	return summary
}

// NeedsAttention reports whether the top startup banner should be shown.
// Routine normal restarts and no-change outcomes stay in the expanded startup
// record below; only unfinished/failed recovery, first-start restore work and
// skipped manual-sync items surface at the top.
func (v *HarnessStartupRecord) NeedsAttention() bool {
	if v == nil {
		return false
	}
	status := strings.ToLower(strings.TrimSpace(v.Status))
	switch status {
	case "failed", "partial", "running", "pending":
		return true
	}
	for _, item := range v.Items {
		switch strings.ToLower(strings.TrimSpace(item.Status)) {
		case "failed", "partial", "running", "pending":
			return true
		}
	}
	trigger := strings.ToLower(strings.TrimSpace(v.Trigger))
	if trigger == "normal_restart" {
		// A takeover-mode skip is an abnormal recovery block (for example a
		// busy lock or invalid connection binding); disabled-mode skips are
		// expected and remain in the details section only.
		return status == "skipped" && strings.EqualFold(strings.TrimSpace(v.Mode), ConnectionModeTakeover)
	}
	if trigger == "container_first_start" {
		return true
	}
	for _, item := range v.Items {
		switch strings.ToLower(strings.TrimSpace(item.Status)) {
		case "restored", "skipped", "manual":
			return true
		}
	}
	return false
}

type HarnessPageView struct {
	NativeMode   bool                    `json:"-"`
	ReadOnly     bool                    `json:"read_only,omitempty"`
	Container    string                  `json:"container"`
	User         string                  `json:"user"`
	MagpieState  string                  `json:"magpie_state"`
	MagpieLabel  string                  `json:"magpie_label"`
	MagpieTarget string                  `json:"magpie_target,omitempty"`
	GeneratedAt  string                  `json:"generated_at"`
	Tools        []HarnessToolView       `json:"tools"`
	Dependencies []HarnessDependencyView `json:"dependencies,omitempty"`
	Startup      *HarnessStartupRecord   `json:"startup_record,omitempty"`
	LastSync     *SyncResultView         `json:"last_sync,omitempty"`
}

// ShowStartupBanner controls whether the attention banner is rendered above
// the Harness cards. The detailed startup record below is always available.
func (v HarnessPageView) ShowStartupBanner() bool {
	return v.Startup != nil && v.Startup.NeedsAttention()
}

// DependenciesPending reports whether dependency probes have not completed
// yet. Placeholder rows carry no verdict and must not enable repair actions.
func (v HarnessPageView) DependenciesPending() bool {
	if len(v.Dependencies) == 0 {
		return false
	}
	for _, dep := range v.Dependencies {
		if dep.Pending {
			return true
		}
	}
	return false
}

// DependenciesNeedRepair reports whether any required runtime dependency
// (Node/npm/pnpm) is missing or unusable. Corepack is optional and never blocks.
func (v HarnessPageView) DependenciesNeedRepair() bool {
	for _, dep := range v.Dependencies {
		if dep.Pending {
			continue
		}
		if dep.Required && !dep.Available {
			return true
		}
	}
	return false
}

// DependenciesCanRepair reports whether the Web auto-repair action has a
// meaningful path to try: Node must be usable (repair never installs Node) and
// at least one of npm/pnpm must be missing or unavailable.
func (v HarnessPageView) DependenciesCanRepair() bool {
	if v.DependenciesPending() {
		return false
	}
	nodeAvailable := false
	targetMissing := false
	for _, dep := range v.Dependencies {
		switch dep.Name {
		case "node":
			nodeAvailable = dep.Available
		case "npm", "pnpm":
			if !dep.Available {
				targetMissing = true
			}
		}
	}
	return nodeAvailable && targetMissing
}

func (v HarnessPageView) DependenciesTone() string {
	if v.DependenciesPending() {
		return "muted"
	}
	if v.DependenciesNeedRepair() {
		return "warn"
	}
	return "ok"
}

func (v HarnessPageView) DependenciesLabel() string {
	if v.DependenciesPending() {
		return "加载中…"
	}
	if v.DependenciesNeedRepair() {
		return "需要处理"
	}
	return "依赖就绪"
}

func harnessDisplayPath(path, home string) string {
	if home != "" && strings.HasPrefix(path, home) {
		return "~" + strings.TrimPrefix(path, home)
	}
	return path
}

func harnessTaskEntryDisplay(cfg Config, tool HarnessTool) string {
	home := cfg.Home
	if tool.ID == "claude" {
		return harnessDisplayPath(filepath.Join(filepath.Dir(harnessBinDir(cfg)), "bin", "claude"), home)
	}
	wrapper := cfg.CodexWrapperPath
	if tool.ID == "dsh" {
		wrapper = cfg.DSHWrapperPath
	}
	return harnessDisplayPath(wrapper, home)
}

func harnessWrapperReady(cfg Config, tool HarnessTool) bool {
	if tool.Direct {
		return true
	}
	wrapper := cfg.CodexWrapperPath
	if tool.ID == "dsh" {
		wrapper = cfg.DSHWrapperPath
	}
	info, err := os.Stat(wrapper)
	return err == nil && !info.IsDir()
}

// buildHarnessToolView gathers the local (network-free) state of one tool.
func buildHarnessToolView(cfg Config, selection harnessSelection, tool HarnessTool) HarnessToolView {
	cfg = cfg.withDefaults()
	view := HarnessToolView{
		ID:              tool.ID,
		Name:            tool.Name,
		Package:         tool.Package,
		Direct:          tool.Direct,
		InstallSource:   "镜像预装",
		InitialVersion:  selection.Initial[tool.ID],
		CurrentVersion:  selection.Current[tool.ID],
		PreviousVersion: selection.Previous[tool.ID],
		CLIPath:         harnessLinkPath(cfg, tool.ID),
		CLIDisplay:      harnessDisplayPath(harnessLinkPath(cfg, tool.ID), cfg.Home),
		TaskEntry:       harnessTaskEntryDisplay(cfg, tool),
		TaskEntryText:   harnessTaskEntryDisplay(cfg, tool),
	}
	if view.CurrentVersion != "" && view.InitialVersion != "" && view.CurrentVersion != view.InitialVersion {
		view.InstallSource = "用户安装"
	}
	if info, err := os.Stat(view.CLIPath); err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
		view.Executable = true
		view.ExecutableText = "可执行"
	} else if err == nil && !info.IsDir() {
		view.Executable = false
		view.ExecutableText = "不可执行"
	} else {
		view.Executable = false
		view.ExecutableText = "未安装"
	}
	if !tool.Direct {
		wrapper := cfg.CodexWrapperPath
		if tool.ID == "dsh" {
			wrapper = cfg.DSHWrapperPath
		}
		view.TaskEntry = wrapper
		if harnessWrapperReady(cfg, tool) {
			view.TaskEntryText = harnessDisplayPath(wrapper, cfg.Home) + " · 已就绪"
		} else {
			view.TaskEntryText = harnessDisplayPath(wrapper, cfg.Home) + " · 未找到"
		}
	} else {
		view.TaskEntryText = view.CLIDisplay + " · 直接调用"
	}

	if tool.ID == "dsh" {
		view.Compatibility = dshCompatibilityFor(cfg, view.CurrentVersion)
		profileView := dshProfileViewForConfig(cfg)
		view.DSHProfile = &profileView
	}

	home := cfg.Home
	switch tool.ID {
	case "dsh":
		profilePath := filepath.Join(home, ".dsh", "profiles", "multica", "cordis.patch.yml")
		globalPath := filepath.Join(home, ".dsh", "cordis.patch.yml")
		view.Files = []HarnessFileView{
			harnessFileView(home, profilePath),
			harnessFileView(home, globalPath),
		}
		profileSummary, profileMCP := parseDSHSummaryFiles(profilePath)
		globalSummary, globalMCP := parseDSHSummaryFiles(globalPath)
		view.Summary = mergeDSHSummaries(profileSummary, globalSummary, profileMCP, globalMCP)
	case "codex":
		configPath := filepath.Join(home, ".codex", "config.toml")
		modelsPath := filepath.Join(home, ".codex", "models.json")
		view.Files = []HarnessFileView{
			harnessFileView(home, configPath),
			harnessFileView(home, modelsPath),
		}
		view.Summary = parseCodexSummary(configPath, modelsPath)
	case "claude":
		settingsPath := filepath.Join(home, ".claude", "settings.json")
		userConfigPath := filepath.Join(home, ".claude.json")
		view.Files = []HarnessFileView{
			harnessFileView(home, settingsPath),
			harnessFileView(home, userConfigPath),
		}
		view.Summary = parseClaudeSummary(settingsPath, userConfigPath)
	}
	for _, file := range view.Files {
		if file.Missing {
			view.MissingFiles = append(view.MissingFiles, file.Display)
		}
	}
	if view.Summary.KeyStatus == "" {
		if tool.ID == "claude" {
			view.Summary.KeyStatus = "文件凭据未写入"
		} else {
			view.Summary.KeyStatus = "任务密钥未知"
		}
	}
	if view.Summary.ManagedModels == 0 && tool.ID != "claude" {
		view.Summary.ManagedModels = 0
	}
	// Defaults for display.
	if view.Summary.DefaultModel == "" {
		view.Summary.DefaultModel = "未设置"
	}
	if view.Summary.Gateway == "" {
		view.Summary.Gateway = "未配置"
	}
	return view
}

func harnessFileView(home, path string) HarnessFileView {
	display := harnessDisplayPath(path, home)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return HarnessFileView{Path: path, Display: display, Exists: false, Missing: true}
	}
	return HarnessFileView{Path: path, Display: display, Exists: true, Note: "已写入"}
}

func (s HarnessConfigSummary) empty() bool {
	return s.ManagedModels == 0 && s.MCPCount == 0 && s.Gateway == "" && s.DefaultModel == ""
}

func mapString(m map[string]any, keys ...string) string {
	for _, key := range keys {
		if value, ok := m[key]; ok {
			if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
				return strings.TrimSpace(text)
			}
		}
	}
	return ""
}

func parseDSHSummary(path string) HarnessConfigSummary {
	summary, _ := parseDSHSummaryFiles(path)
	return summary
}

func parseDSHSummaryFiles(path string) (HarnessConfigSummary, map[string]bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return HarnessConfigSummary{}, map[string]bool{}
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return HarnessConfigSummary{}, map[string]bool{}
	}
	summary := HarnessConfigSummary{}
	mcpServers := collectDSHMCPServers(doc)
	summary.MCPCount = len(mcpServers)
	var rootMap map[string]any
	if typed, ok := doc.(map[string]any); ok {
		rootMap = typed
	} else if list, ok := doc.([]any); ok {
		for _, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := entry["id"].(string)
			if id == "llm-pi-ai" {
				if cfg, ok := entry["config"].(map[string]any); ok {
					rootMap = cfg
				}
			}
			if id == "agent-default-model" {
				if cfg, ok := entry["config"].(map[string]any); ok {
					if model := mapString(cfg, "model"); model != "" {
						summary.DefaultModel = model
					}
				}
			}
		}
	}
	if rootMap == nil {
		return summary, mcpServers
	}
	providers, _ := rootMap["providers"].(map[string]any)
	provider, _ := providers["magpie"].(map[string]any)
	if provider != nil {
		summary.Gateway = mapString(provider, "baseURL", "base_url", "baseUrl")
		if models, ok := provider["models"].([]any); ok {
			summary.ManagedModels = len(models)
		}
		if key := mapString(provider, "apiKey", "api_key"); key != "" {
			summary.KeyStatus = "任务密钥可用"
		} else if env := mapString(provider, "apiKeyEnv"); env != "" {
			summary.KeyStatus = "任务密钥可用"
		}
	}
	if summary.DefaultModel == "" {
		for _, key := range []string{"default", "defaultModel", "default_model", "model"} {
			if value := mapString(rootMap, key); value != "" {
				summary.DefaultModel = value
				break
			}
		}
	}
	if summary.KeyStatus == "" {
		summary.KeyStatus = "任务密钥不可用"
	}
	return summary, mcpServers
}

func mergeDSHSummaries(profile, global HarnessConfigSummary, profileMCP, globalMCP map[string]bool) HarnessConfigSummary {
	merged := profile
	if merged.ManagedModels == 0 {
		merged.ManagedModels = global.ManagedModels
	}
	if merged.DefaultModel == "" {
		merged.DefaultModel = global.DefaultModel
	}
	if merged.Gateway == "" {
		merged.Gateway = global.Gateway
	}
	if merged.KeyStatus != "任务密钥可用" && global.KeyStatus == "任务密钥可用" {
		merged.KeyStatus = global.KeyStatus
	}
	mcpServers := map[string]bool{}
	for name := range profileMCP {
		mcpServers[name] = true
	}
	for name := range globalMCP {
		mcpServers[name] = true
	}
	merged.MCPCount = len(mcpServers)
	return merged
}

func collectDSHMCPServers(root any) map[string]bool {
	seen := map[string]bool{}
	register := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" {
			seen[name] = true
		}
	}
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if key == "mcpServers" || key == "mcp_servers" || key == "servers" {
					if m, ok := child.(map[string]any); ok {
						for name := range m {
							if strings.HasPrefix(name, "magpie-") {
								register(name)
							}
						}
					}
				}
				walk(child)
			}
		case []any:
			for _, item := range typed {
				if entry, ok := item.(map[string]any); ok {
					if name, _ := entry["name"].(string); strings.HasPrefix(name, "magpie-") {
						register(name)
					}
					if id, _ := entry["id"].(string); strings.HasPrefix(id, "mcp-magpie-") {
						register(strings.TrimPrefix(id, "mcp-"))
					} else if strings.HasPrefix(id, "mcps") || id == "mcp" {
						if cfg, ok := entry["config"].(map[string]any); ok {
							walk(cfg)
						}
					}
				}
				walk(item)
			}
		}
	}
	walk(root)
	return seen
}

func parseCodexSummary(configPath, modelsPath string) HarnessConfigSummary {
	summary := HarnessConfigSummary{}
	raw, err := os.ReadFile(configPath)
	if err == nil {
		var doc map[string]any
		if toml.Unmarshal(raw, &doc) == nil {
			if model := mapString(doc, "model"); model != "" {
				summary.DefaultModel = model
			}
			if providers, ok := doc["model_providers"].(map[string]any); ok {
				if provider, ok := providers["magpie"].(map[string]any); ok {
					summary.Gateway = mapString(provider, "base_url", "baseURL")
					if env := mapString(provider, "env_key"); env != "" {
						summary.KeyStatus = "任务密钥可用"
					} else if token := mapString(provider, "experimental_bearer_token"); token != "" {
						summary.KeyStatus = "任务密钥可用"
					}
				}
			}
			if servers, ok := doc["mcp_servers"].(map[string]any); ok {
				for name := range servers {
					if strings.HasPrefix(name, "magpie-") {
						summary.MCPCount++
					}
				}
			}
		}
	}
	if modelsRaw, err := os.ReadFile(modelsPath); err == nil {
		var catalog map[string]any
		if json.Unmarshal(modelsRaw, &catalog) == nil {
			if list, ok := catalog["models"].([]any); ok {
				summary.ManagedModels = len(list)
			}
		}
	}
	if summary.KeyStatus == "" {
		summary.KeyStatus = "任务密钥不可用"
	}
	return summary
}

func parseClaudeSummary(settingsPath, userConfigPath string) HarnessConfigSummary {
	summary := HarnessConfigSummary{KeyStatus: "文件凭据未写入"}
	if raw, err := os.ReadFile(settingsPath); err == nil {
		var settings map[string]any
		if json.Unmarshal(raw, &settings) == nil {
			if env, ok := settings["env"].(map[string]any); ok {
				summary.Gateway = mapString(env, "ANTHROPIC_BASE_URL")
				if token := mapString(env, "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"); token != "" {
					summary.KeyStatus = "文件凭据已写入"
				}
				summary.DefaultModel = mapString(env, "ANTHROPIC_MODEL")
			}
			if picker, ok := settings["modelPicker"].(map[string]any); ok {
				if options, ok := picker["options"].([]any); ok {
					summary.ManagedModels = len(options)
				}
			}
		}
	}
	if raw, err := os.ReadFile(userConfigPath); err == nil {
		var config map[string]any
		if json.Unmarshal(raw, &config) == nil {
			if servers, ok := config["mcpServers"].(map[string]any); ok {
				for name := range servers {
					if strings.HasPrefix(name, "magpie-") {
						summary.MCPCount++
					}
				}
			}
		}
	}
	return summary
}

// harnessStartupLastRestore returns a human-readable restore summary for one
// tool based on the latest startup record and sync reconciliation state.
func (v *HarnessPageView) applyStartupRecord(record *HarnessStartupRecord) {
	v.Startup = record
	if record == nil {
		return
	}
	byTool := map[string]HarnessStartupItem{}
	for _, item := range record.Items {
		byTool[item.Tool] = item
	}
	for index := range v.Tools {
		if item, ok := byTool[v.Tools[index].ID]; ok {
			v.Tools[index].Summary.LastRestore = startupRestoreSummary(record.At, item)
		}
	}
}

func startupRestoreSummary(at string, item HarnessStartupItem) string {
	status := ""
	switch item.Status {
	case "restored", "ok", "success":
		status = "回读通过"
	case "unchanged":
		status = "无需变更"
	case "skipped", "manual":
		status = "启动时跳过"
	case "failed":
		status = "恢复失败"
	case "partial":
		status = "部分完成"
	case "pending", "running":
		status = "等待恢复"
	default:
		status = item.Label
	}
	if status == "" {
		status = item.Status
	}
	if parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(at)); err == nil {
		return parsed.In(time.Local).Format("15:04") + " · " + status
	}
	return status
}

func readHarnessStartupRecord(cfg Config) *HarnessStartupRecord {
	raw, err := os.ReadFile(cfg.HarnessStartupFile)
	if err != nil {
		return nil
	}
	var record HarnessStartupRecord
	if json.Unmarshal(raw, &record) != nil {
		return nil
	}
	return &record
}

func writeHarnessStartupRecord(cfg Config, record HarnessStartupRecord) {
	raw, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Dir(cfg.HarnessStartupFile)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = writeFileAtomic(cfg.HarnessStartupFile, append(raw, '\n'), 0o644)
}
