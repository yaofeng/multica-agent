package render

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

// RefusalClass classifies why a tool configuration cannot be written. The Web
// layer maps these stable ids to the five Chinese reasons shown on /sync.
type RefusalClass string

const (
	RefusalParse              RefusalClass = "parse"
	RefusalUnsafeEdit         RefusalClass = "unsafe_edit"
	RefusalPath               RefusalClass = "path"
	RefusalUnwritable         RefusalClass = "unwritable"
	RefusalCredentialConflict RefusalClass = "credential_conflict"
)

// Label returns the Chinese label for a refusal class.
func (c RefusalClass) Label() string {
	switch c {
	case RefusalParse:
		return "无法解析"
	case RefusalUnsafeEdit:
		return "无法安全修改"
	case RefusalPath:
		return "路径不在允许的目录内"
	case RefusalUnwritable:
		return "目录不可写"
	case RefusalCredentialConflict:
		return "凭据冲突"
	default:
		return "无法安全修改"
	}
}

// Refusal is one structured reason a tool or file cannot be written.
type Refusal struct {
	Class  RefusalClass `json:"class"`
	Path   string       `json:"path,omitempty"`
	Reason string       `json:"reason"`
}

// DiffRow is one summary row in a file preview. Key is a stable, unique
// identifier for the row within its file. Secret rows never carry the
// credential value; EnvRef names the environment variable reference instead.
type DiffRow struct {
	Key    string `json:"key,omitempty"`
	Kind   string `json:"kind"`
	Label  string `json:"label"`
	Old    string `json:"old,omitempty"`
	New    string `json:"new,omitempty"`
	Secret bool   `json:"secret,omitempty"`
	EnvRef string `json:"env_ref,omitempty"`
}

// FilePlan summarizes one target file in a sync preview.
type FilePlan struct {
	Path            string    `json:"path"`
	Existed         bool      `json:"existed"`
	Changed         bool      `json:"changed"`
	Added           int       `json:"added,omitempty"`
	Updated         int       `json:"updated,omitempty"`
	Removed         int       `json:"removed,omitempty"`
	Retained        int       `json:"retained,omitempty"`
	Rows            []DiffRow `json:"rows,omitempty"`
	Blocked         bool      `json:"blocked,omitempty"`
	Refusal         *Refusal  `json:"refusal,omitempty"`
	GenerateOnWrite bool      `json:"generate_on_write,omitempty"`
	Note            string    `json:"note,omitempty"`
	UnlistedRows    int       `json:"unlisted_rows,omitempty"`
}

// TargetPlan summarizes one selected tool in a sync preview.
type TargetPlan struct {
	Tool            string     `json:"tool"`
	Blocked         bool       `json:"blocked,omitempty"`
	BlockedClass    string     `json:"blocked_class,omitempty"`
	BlockedPath     string     `json:"blocked_path,omitempty"`
	BlockedReason   string     `json:"blocked_reason,omitempty"`
	Files           []FilePlan `json:"files"`
	ChangedFiles    int        `json:"changed_files"`
	Refusals        []Refusal  `json:"refusals,omitempty"`
	KeyStatus       string     `json:"key_status,omitempty"`
	UnmanagedModels []string   `json:"unmanaged_models,omitempty"`
}

// PlanInput is the sync selection and model snapshot used for a preview or
// apply. Models comes from the Magpie "refresh models" snapshot; Plan never
// contacts the gateway.
type PlanInput struct {
	Targets            []string `json:"targets"`
	Contents           []string `json:"contents"`
	Models             []Model  `json:"-"`
	PreviousModels     []Model  `json:"-"`
	OverwriteUnmanaged bool     `json:"overwrite_unmanaged,omitempty"`
	DefaultModel       string   `json:"default_model,omitempty"`
	ChangeDefault      bool     `json:"change_default_model,omitempty"`
	// MCPServers nil preserves the historical fixed four-server scope. A
	// non-nil slice (possibly empty) is an explicit dynamic MCP selection.
	MCPServers         []MCPServer     `json:"-"`
	MCPPreviousServers []MCPServer     `json:"-"`
	MCPManifest        []MCPOwnedEntry `json:"-"`
	MCPCleanup         []string        `json:"-"`
}

type toolPlanData struct {
	tool                string
	order               []string
	files               map[string]*FilePlan
	oldHashes           map[string]string
	existed             map[string]bool
	desired             map[string]fileTransactionEntry
	desiredOrder        []string
	refusals            []Refusal
	deferredCatalogPath string
	unmanaged           []string
}

// SyncPlan is one computed plan. Summaries are safe to serialize; desired file
// contents stay unexported and are never returned as JSON.
type SyncPlan struct {
	Input     PlanInput
	Targets   []TargetPlan       `json:"targets"`
	Warnings  []string           `json:"warnings,omitempty"`
	KeyStatus string             `json:"key_status,omitempty"`
	Cleanup   []CleanupCandidate `json:"cleanup_candidates,omitempty"`

	data            map[string]*toolPlanData
	ownedMCP        []MCPOwnedEntry
	fileFingerprint string
	cfg             Config
	snapshotModels  []Model
}

// FileFingerprint returns a hash over every observed/relevant target file's
// path, presence, current content, desired content and blocked state.
func (p *SyncPlan) FileFingerprint() string {
	if p == nil {
		return ""
	}
	return p.fileFingerprint
}

// SnapshotModels returns the managed model snapshot to persist after apply.
// IDs whose fetched entry collided with a preserved unmanaged entry are
// excluded so a later sync does not mistake that unmanaged entry for owned.
// CleanupCandidates returns every previously managed MCP entry found on disk
// that is no longer selected. The list is complete and is not capped by the
// diff row limit; callers decide which deletable candidates to include.
func (p *SyncPlan) CleanupCandidates() []CleanupCandidate {
	if p == nil {
		return nil
	}
	return append([]CleanupCandidate(nil), p.Cleanup...)
}

// OwnedMCPEntries returns the manifest entries observed or written by this
// plan. Callers persist them per successful tool only.
func (p *SyncPlan) OwnedMCPEntries() []MCPOwnedEntry {
	if p == nil {
		return nil
	}
	return append([]MCPOwnedEntry(nil), p.ownedMCP...)
}

func (p *SyncPlan) SnapshotModels() []Model {
	if p == nil || p.snapshotModels == nil {
		return nil
	}
	out := make([]Model, len(p.snapshotModels))
	for index, model := range p.snapshotModels {
		out[index] = copyModel(model)
	}
	return out
}

func copyModel(model Model) Model {
	out := Model{ID: model.ID}
	if model.DisplayName != nil {
		value := *model.DisplayName
		out.DisplayName = &value
	}
	if model.ContextWindow != nil {
		value := *model.ContextWindow
		out.ContextWindow = &value
	}
	if model.MaxTokens != nil {
		value := *model.MaxTokens
		out.MaxTokens = &value
	}
	if model.Input != nil {
		out.Input = append([]string{}, model.Input...)
	}
	return out
}

func snapshotModelsFromInput(input PlanInput, conflicts map[string]bool) []Model {
	if input.Models == nil {
		return nil
	}
	out := make([]Model, 0, len(input.Models))
	for _, model := range input.Models {
		if !input.OverwriteUnmanaged && conflicts[model.ID] {
			continue
		}
		out = append(out, copyModel(model))
	}
	return out
}

type planCollector struct {
	plan *SyncPlan
	data *toolPlanData
}

func newToolPlanData(tool string) *toolPlanData {
	return &toolPlanData{
		tool:      tool,
		files:     make(map[string]*FilePlan),
		oldHashes: make(map[string]string),
		existed:   make(map[string]bool),
		desired:   make(map[string]fileTransactionEntry),
	}
}

// canonicalTargets keeps only supported tools in write order.
func canonicalTargets(input []string) []string {
	wanted := make(map[string]bool)
	for _, tool := range input {
		switch tool {
		case "dsh", "codex", "claude":
			wanted[tool] = true
		}
	}
	if len(wanted) == 0 && len(input) == 0 {
		for _, tool := range []string{"dsh", "codex", "claude"} {
			wanted[tool] = true
		}
	}
	out := make([]string, 0, 3)
	for _, tool := range []string{"dsh", "codex", "claude"} {
		if wanted[tool] {
			out = append(out, tool)
		}
	}
	return out
}

func contentSelection(contents []string) selectionFlags {
	if len(contents) == 0 {
		return selectionFlags{Models: true, MCP: true}
	}
	var flags selectionFlags
	for _, item := range contents {
		switch item {
		case "models":
			flags.Models = true
		case "mcp":
			flags.MCP = true
		case "provider":
			flags.Provider = true
		}
	}
	return flags
}

// toolDisplayName is only used in warning text; the Web layer has its own
// display names.
func toolWarningName(tool string) string {
	switch tool {
	case "codex":
		return "Codex"
	case "claude":
		return "Claude Code"
	default:
		return tool
	}
}

// Plan computes a sync preview without writing any file or temporary file.
func Plan(cfg Config, input PlanInput) (*SyncPlan, error) {
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		return nil, errors.New("MAGPIE_BASE_URL is not set")
	}
	if err := validateBaseURL(cfg.BaseURL); err != nil {
		return nil, fmt.Errorf("invalid MAGPIE_BASE_URL: %w", err)
	}
	if input.ChangeDefault {
		cfg.DefaultModel = input.DefaultModel
	} else {
		cfg.DefaultModel = ""
	}
	selection := contentSelection(input.Contents)
	plan := &SyncPlan{
		Input:     input,
		data:      make(map[string]*toolPlanData),
		KeyStatus: NewProcessKeyStatus(cfg),
		cfg:       cfg,
	}
	renderer := NewRenderer(cfg)
	renderer.selection = selection
	renderer.forceDefaultModel = input.ChangeDefault && input.DefaultModel != ""
	if input.Models != nil {
		renderer.fetched = append([]Model{}, input.Models...)
	} else {
		renderer.fetched = nil
	}
	renderer.modelsFetched = true
	renderer.previousModels = append([]Model(nil), input.PreviousModels...)
	renderer.overwriteUnmanaged = input.OverwriteUnmanaged
	renderer.unmanagedConflicts = make(map[string]bool)
	renderer.mcpServers = append([]MCPServer(nil), input.MCPServers...)
	renderer.mcpDynamic = input.MCPServers != nil
	renderer.mcpPreviousServers = append([]MCPServer(nil), input.MCPPreviousServers...)
	renderer.mcpManifest = make(map[string]MCPOwnedEntry)
	for _, entry := range input.MCPManifest {
		if entry.Tool == "" || entry.Service == "" || entry.File == "" {
			continue
		}
		renderer.mcpManifest[manifestKey(entry.Tool, entry.File, entry.Service)] = entry
	}
	renderer.mcpCleanup = make(map[string]bool)
	for _, id := range input.MCPCleanup {
		renderer.mcpCleanup[strings.TrimSpace(id)] = true
	}
	renderer.mcpCandidates = nil
	renderer.mcpOwnedOut = make(map[string]MCPOwnedEntry)
	renderer.warnDefaultModelMissing()
	collector := &planCollector{plan: plan}
	renderer.plan = collector
	targets := canonicalTargets(input.Targets)
	for _, tool := range targets {
		renderer.tool = tool
		data := newToolPlanData(tool)
		collector.data = data
		plan.data[tool] = data
		renderer.dshRefusedFiles = nil
		renderer.stepApplied = false
		if selection.Models || selection.MCP || selection.Provider {
			var err error
			switch tool {
			case "dsh":
				if selection.Models || selection.MCP {
					_, err = runRendererSafely(renderer.renderDSH)
				}
			case "codex":
				_, err = runRendererSafely(renderer.renderCodex)
			case "claude":
				if selection.Models || selection.MCP {
					_, err = runRendererSafely(renderer.renderClaude)
				}
			}
			if err != nil {
				renderer.warnf("%s rendering failed: %v", toolWarningName(tool), err)
			}
		}
	}
	plan.Warnings = append([]string(nil), renderer.warnings...)
	plan.snapshotModels = snapshotModelsFromInput(input, renderer.unmanagedConflicts)
	plan.Cleanup = append([]CleanupCandidate(nil), renderer.mcpCandidates...)
	plan.ownedMCP = renderer.ownedOutput()
	plan.finish(targets)
	plan.computeFingerprint()
	return plan, nil
}

func (p *SyncPlan) finish(targets []string) {
	for _, tool := range targets {
		data := p.data[tool]
		target := TargetPlan{Tool: tool, Files: []FilePlan{}}
		if tool == "dsh" || tool == "codex" {
			target.KeyStatus = p.KeyStatus
		}
		refusalByPath := make(map[string]Refusal)
		for _, refusal := range data.refusals {
			if refusal.Path != "" {
				if _, exists := refusalByPath[refusal.Path]; !exists {
					refusalByPath[refusal.Path] = refusal
				}
			}
		}
		for _, path := range data.order {
			file := *data.files[path]
			if refusal, blocked := refusalByPath[path]; blocked {
				file.Blocked = true
				copied := refusal
				file.Refusal = &copied
				file.Changed = false
			}
			target.Files = append(target.Files, file)
		}
		for _, refusal := range data.refusals {
			if refusal.Path == "" {
				continue
			}
			if _, exists := data.files[refusal.Path]; exists {
				continue
			}
			copied := refusal
			target.Files = append(target.Files, FilePlan{Path: refusal.Path, Blocked: true, Refusal: &copied})
		}
		if len(data.refusals) > 0 {
			target.Blocked = true
			first := data.refusals[0]
			target.BlockedClass = string(first.Class)
			target.BlockedPath = first.Path
			target.BlockedReason = first.Reason
			target.Refusals = append([]Refusal(nil), data.refusals...)
		} else {
			for _, file := range target.Files {
				if file.Changed {
					target.ChangedFiles++
				}
			}
		}
		if len(data.unmanaged) > 0 {
			target.UnmanagedModels = append([]string(nil), data.unmanaged...)
		}
		p.Targets = append(p.Targets, target)
	}
}

func (p *SyncPlan) computeFingerprint() {
	hash := sha256.New()
	// The overwrite flag is part of the preview binding even when it happens
	// not to alter any target content (for example when no unmanaged entries
	// exist): a token confirmed for one mode cannot be reused for the other.
	fmt.Fprintf(hash, "overwrite_unmanaged:%t;", p.Input.OverwriteUnmanaged)
	for _, target := range p.Targets {
		data := p.data[target.Tool]
		fmt.Fprintf(hash, "tool:%s;blocked:%t;", target.Tool, target.Blocked)
		if data == nil {
			continue
		}
		fmt.Fprintf(hash, "refusals:%d;", len(data.refusals))
		for _, refusal := range data.refusals {
			fmt.Fprintf(hash, "r:%s:%s;", refusal.Class, refusal.Path)
			if refusal.Path != "" && !data.hasOrder(refusal.Path) {
				fmt.Fprintf(hash, "rf:%s:%s;", refusal.Path, p.refusalFileFingerprint(target.Tool, refusal.Path))
			}
		}
		// Sort a copy so the fingerprint is independent of the order in which
		// files were discovered, while the preview keeps its display order.
		orderedPaths := append([]string(nil), data.order...)
		sort.Strings(orderedPaths)
		for _, path := range orderedPaths {
			existed := data.existed[path]
			oldHash := data.oldHashes[path]
			newHash := ""
			if entry, ok := data.desired[path]; ok {
				sum := sha256.Sum256([]byte(entry.text))
				newHash = hex.EncodeToString(sum[:])
			}
			generated := false
			if file := data.files[path]; file != nil && file.GenerateOnWrite {
				generated = true
			}
			fmt.Fprintf(hash, "file:%s;%t:%s:%s:%t;", path, existed, oldHash, newHash, generated)
		}
		if target.Blocked {
			fmt.Fprintf(hash, "blocked:%s:%s:%s;", target.BlockedClass, target.BlockedPath, target.BlockedReason)
		}
	}
	p.fileFingerprint = hex.EncodeToString(hash.Sum(nil))
}

// refusalFileFingerprint describes a refused regular target file without
// following symlinks, so a content change between preview and apply is still
// detected when the file itself is blocked from writing.
func (p *SyncPlan) refusalFileFingerprint(tool, path string) string {
	root := p.cfg.Home
	switch tool {
	case "dsh":
		root = p.cfg.DshHome
	case "codex":
		root = p.cfg.CodexHome
	}
	if strings.TrimSpace(root) == "" {
		return "unknown"
	}
	exists, err := checkSafePath(root, path, controlledPathFile)
	if err != nil {
		info, lerr := os.Lstat(path)
		if lerr != nil {
			return "unsafe:absent"
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(path)
			if rerr != nil {
				return "unsafe:symlink:unreadable"
			}
			sum := sha256.Sum256([]byte(target))
			return "unsafe:symlink:" + hex.EncodeToString(sum[:])
		}
		return "unsafe:other"
	}
	if !exists {
		info, lerr := os.Lstat(path)
		if os.IsNotExist(lerr) {
			return "absent"
		}
		if lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(path)
			if rerr != nil {
				return "absent"
			}
			sum := sha256.Sum256([]byte(target))
			return "symlink:" + hex.EncodeToString(sum[:])
		}
		return "missing"
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		return "unreadable"
	}
	sum := sha256.Sum256(raw)
	return "file:" + hex.EncodeToString(sum[:])
}

// NewProcessKeyStatus reports whether a newly started DSH/Codex process would
// read the same key: "available" when the process environment MAGPIE_API_KEY
// matches the effective key, "missing" when absent, "mismatch" when different.
// Values are compared by SHA-256 and never returned.
func NewProcessKeyStatus(cfg Config) string {
	env := cfg.Env
	if env == nil {
		env = os.Environ()
	}
	value, ok := lookupEnvValue(env, APIKeyEnv)
	if !ok || value == "" {
		return "missing"
	}
	if cfg.APIKey == "" {
		return "mismatch"
	}
	left := sha256.Sum256([]byte(strings.TrimSpace(value)))
	right := sha256.Sum256([]byte(cfg.APIKey))
	if left == right {
		return "available"
	}
	return "mismatch"
}

func lookupEnvValue(env []string, name string) (string, bool) {
	found := false
	value := ""
	prefix := name + "="
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			value = strings.TrimSpace(entry[len(prefix):])
			found = true
		}
	}
	return value, found
}

// notePlanPath records an unchanged candidate target path for the preview and
// fingerprint. It never reads or writes outside the inspected path.
func (r *Renderer) notePlanPath(path string) {
	if r.plan == nil || r.plan.data == nil {
		return
	}
	data := r.plan.data
	path = filepath.Clean(path)
	if _, exists := data.files[path]; exists {
		return
	}
	info, err := os.Lstat(path)
	existed := false
	oldHash := ""
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return
		}
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return
		}
		existed = true
		sum := sha256.Sum256(raw)
		oldHash = hex.EncodeToString(sum[:])
	} else if !os.IsNotExist(err) {
		return
	}
	data.existed[path] = existed
	data.oldHashes[path] = oldHash
	data.order = append(data.order, path)
	data.files[path] = &FilePlan{Path: path, Existed: existed, Changed: false}
}

// noteDeferredPlanFile records a target file whose content is generated by a
// tool at apply time (for example a missing Codex model catalog). Preview
// lists the file without creating directories or running the tool.
func (r *Renderer) noteDeferredPlanFile(path string) {
	if r.plan == nil || r.plan.data == nil {
		return
	}
	data := r.plan.data
	path = filepath.Clean(path)
	if _, exists := data.files[path]; exists {
		return
	}
	data.existed[path] = false
	data.oldHashes[path] = ""
	data.order = append(data.order, path)
	data.files[path] = &FilePlan{
		Path: path, Existed: false, Changed: true,
		GenerateOnWrite: true, Note: "写入时生成",
	}
	data.deferredCatalogPath = path
}

func (r *Renderer) recordRefusal(class RefusalClass, path, reason string) {
	if r.plan == nil || r.plan.data == nil {
		return
	}
	path = strings.TrimSpace(path)
	reason = strings.TrimSpace(reason)
	data := r.plan.data
	for _, existing := range data.refusals {
		if existing.Class == class && existing.Path == path && existing.Reason == reason {
			return
		}
	}
	data.refusals = append(data.refusals, Refusal{Class: class, Path: path, Reason: reason})
}

// warnRefusal records a structured refusal and emits the unchanged warning.
func (r *Renderer) warnRefusal(class RefusalClass, path, format string, args ...any) {
	message := sprintf(format, args...)
	r.recordRefusal(class, path, message)
	r.warnf("%s", message)
}

// classifySafePathError maps checkSafePath failures to the path class unless
// they are plain read/permission failures (unwritable).
func classifySafePathError(err error) RefusalClass {
	if err == nil {
		return RefusalUnsafeEdit
	}
	message := strings.ToLower(err.Error())
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EROFS) {
		return RefusalUnwritable
	}
	if strings.Contains(message, "outside") || strings.Contains(message, "symlink") ||
		strings.Contains(message, "not a regular file") || strings.Contains(message, "not a directory") ||
		strings.Contains(message, "controlled root") {
		return RefusalPath
	}
	if strings.Contains(message, "permission denied") || strings.Contains(message, "read-only") || strings.Contains(message, "operation not permitted") {
		return RefusalUnwritable
	}
	return RefusalPath
}

// classifyWriteCause maps write/preflight failures to a refusal class.
func classifyWriteCause(cause error) RefusalClass {
	if cause == nil {
		return RefusalUnsafeEdit
	}
	message := strings.ToLower(cause.Error())
	if errors.Is(cause, syscall.ENOSPC) || errors.Is(cause, syscall.EROFS) || errors.Is(cause, syscall.EACCES) ||
		errors.Is(cause, syscall.EPERM) || errors.Is(cause, os.ErrPermission) {
		return RefusalUnwritable
	}
	if strings.Contains(message, "symlink") || strings.Contains(message, "non-regular") ||
		strings.Contains(message, "outside") || strings.Contains(message, "not a directory") ||
		strings.Contains(message, "unsafe target") {
		return RefusalPath
	}
	if strings.Contains(message, "not writable") || strings.Contains(message, "permission denied") ||
		strings.Contains(message, "read-only") || strings.Contains(message, "no space") ||
		strings.Contains(message, "operation not permitted") || strings.Contains(message, "cannot write") {
		return RefusalUnwritable
	}
	if strings.Contains(message, "cannot read") || strings.Contains(message, "no such file") {
		return RefusalUnwritable
	}
	return RefusalUnsafeEdit
}

// checkSyncWritePreflight verifies a target and its nearest existing parent
// directory are writable without creating or modifying anything.
func checkSyncWritePreflight(path string) error {
	info, err := os.Lstat(path)
	switch {
	case err == nil:
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to write non-regular target %s", path)
		}
		if err := syscall.Access(path, 2); err != nil {
			return fmt.Errorf("file %s is not writable: %w", path, err)
		}
	case os.IsNotExist(err):
	default:
		return err
	}
	dir := filepath.Dir(path)
	for {
		info, statErr := os.Lstat(dir)
		if statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("refusing to write under symlink directory %s", dir)
			}
			if !info.IsDir() {
				return fmt.Errorf("%s is not a directory", dir)
			}
			if err := syscall.Access(dir, 2); err != nil {
				return fmt.Errorf("directory %s is not writable: %w", dir, err)
			}
			return nil
		}
		if !os.IsNotExist(statErr) {
			return statErr
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return statErr
		}
		dir = parent
	}
}

// capturePlanFileGroup records the desired file writes for a preview. It
// deliberately performs no staging, directory creation or temporary-file
// writes.
func (r *Renderer) capturePlanFileGroup(entries []fileTransactionEntry) (bool, error) {
	if r.plan == nil || r.plan.data == nil {
		return false, nil
	}
	data := r.plan.data
	changedAny := false
	for _, entry := range entries {
		path := filepath.Clean(entry.path)
		info, err := os.Lstat(path)
		existed := false
		oldText := ""
		switch {
		case err == nil:
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				cause := fmt.Errorf("refusing to write %s: target is not a regular file", path)
				r.recordRefusal(RefusalPath, path, cause.Error())
				return false, newFileGroupWriteError(entry.path, cause)
			}
			raw, readErr := os.ReadFile(path)
			if readErr != nil {
				cause := fmt.Errorf("cannot read %s: %v", path, readErr)
				r.recordRefusal(classifyWriteCause(readErr), path, cause.Error())
				return false, newFileGroupWriteError(entry.path, readErr)
			}
			existed = true
			oldText = string(raw)
			_ = info
		case os.IsNotExist(err):
		default:
			r.recordRefusal(classifyWriteCause(err), path, fmt.Sprintf("cannot inspect %s: %v", path, err))
			return false, newFileGroupWriteError(entry.path, err)
		}
		oldHash := ""
		if existed {
			sum := sha256.Sum256([]byte(oldText))
			oldHash = hex.EncodeToString(sum[:])
		}
		if existed && oldText == entry.text {
			if !data.hasOrder(path) {
				data.order = append(data.order, path)
			}
			data.existed[path] = existed
			data.oldHashes[path] = oldHash
			if _, exists := data.files[path]; !exists {
				data.files[path] = &FilePlan{Path: path, Existed: true, Changed: false}
			}
			continue
		}
		if preflightErr := checkSyncWritePreflight(path); preflightErr != nil {
			cause := preflightErr
			r.recordRefusal(classifyWriteCause(cause), path, fmt.Sprintf("cannot write %s: %v", path, cause))
			return false, newFileGroupWriteError(entry.path, cause)
		}
		if !data.hasOrder(path) {
			data.order = append(data.order, path)
		}
		data.existed[path] = existed
		data.oldHashes[path] = oldHash
		rows, added, updated, removed, retained, unlisted := computeDiffRows(r.cfg, r.tool, path, oldText, entry.text)
		data.files[path] = &FilePlan{
			Path: path, Existed: existed, Changed: true,
			Added: added, Updated: updated, Removed: removed, Retained: retained, Rows: rows, UnlistedRows: unlisted,
		}
		if _, exists := data.desired[path]; !exists {
			data.desiredOrder = append(data.desiredOrder, path)
		}
		data.desired[path] = entry
		changedAny = true
	}
	return changedAny, nil
}

func (d *toolPlanData) hasOrder(path string) bool {
	for _, existing := range d.order {
		if existing == path {
			return true
		}
	}
	return false
}

// ApplyOptions controls one sync write. SkipClaude corresponds to the absence
// of the per-request Claude consent checkbox.
type ApplyOptions struct {
	SkipClaude bool
	Progress   func(ApplyProgress)
}

// ApplyProgress reports per-tool write phases to the operation poller.
type ApplyProgress struct {
	Tool   string `json:"tool"`
	Phase  string `json:"phase"`
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// ApplyTargetResult is the persisted outcome for one tool.
type ApplyTargetResult struct {
	Tool               string       `json:"tool"`
	Status             string       `json:"status"`
	Reason             string       `json:"reason,omitempty"`
	Class              RefusalClass `json:"class,omitempty"`
	RestoreFailedFiles []string     `json:"restore_failed_files,omitempty"`
	Files              []string     `json:"files,omitempty"`
	KeyStatus          string       `json:"key_status,omitempty"`
}

// ApplyResult summarizes one apply pass.
type ApplyResult struct {
	Targets  []ApplyTargetResult `json:"targets"`
	Warnings []string            `json:"warnings,omitempty"`
}

func emitProgress(opts ApplyOptions, event ApplyProgress) {
	if opts.Progress != nil {
		opts.Progress(event)
	}
}

// Apply writes the selected tools in DSH, Codex, Claude order. Each tool is
// independent: it stages, renames, reads back and restores its own original
// files on failure while the remaining tools continue.
func Apply(cfg Config, plan *SyncPlan, opts ApplyOptions) ApplyResult {
	result := ApplyResult{Targets: []ApplyTargetResult{}}
	if plan == nil {
		return result
	}
	result.Warnings = append(result.Warnings, plan.Warnings...)
	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if plan.Input.ChangeDefault {
		cfg.DefaultModel = plan.Input.DefaultModel
	} else {
		cfg.DefaultModel = ""
	}
	for _, target := range plan.Targets {
		tool := target.Tool
		item := ApplyTargetResult{Tool: tool, KeyStatus: target.KeyStatus}
		if target.Blocked {
			item.Status = "blocked"
			item.Class = RefusalClass(target.BlockedClass)
			item.Reason = target.BlockedReason
			result.Targets = append(result.Targets, item)
			emitProgress(opts, ApplyProgress{Tool: tool, Phase: "blocked", Reason: item.Reason})
			continue
		}
		if tool == "claude" && opts.SkipClaude {
			item.Status = "skipped"
			result.Targets = append(result.Targets, item)
			emitProgress(opts, ApplyProgress{Tool: tool, Phase: "skipped"})
			continue
		}
		data := plan.data[tool]
		if data == nil {
			item.Status = "unchanged"
			result.Targets = append(result.Targets, item)
			emitProgress(opts, ApplyProgress{Tool: tool, Phase: "unchanged"})
			continue
		}
		entries := make([]fileTransactionEntry, 0, len(data.desiredOrder)+1)
		if tool == "codex" && data.deferredCatalogPath != "" {
			generator := NewRenderer(cfg)
			if plan.Input.Models != nil {
				generator.fetched = append([]Model{}, plan.Input.Models...)
			}
			generator.modelsFetched = true
			generator.previousModels = append([]Model(nil), plan.Input.PreviousModels...)
			generator.overwriteUnmanaged = plan.Input.OverwriteUnmanaged
			rendered, err := generator.generateCodexCatalog()
			if err != nil {
				item.Status = "unwritten"
				item.Reason = safeReason(cfg, fmt.Errorf("cannot update the Codex model catalog at %s: %v", data.deferredCatalogPath, err))
				item.Files = append([]string{data.deferredCatalogPath}, templateDesiredFiles(data)...)
				result.Targets = append(result.Targets, item)
				emitProgress(opts, ApplyProgress{Tool: tool, Phase: item.Status, Reason: item.Reason})
				continue
			}
			if _, err := parseJSONOrdered([]byte(rendered)); err != nil {
				item.Status = "unwritten"
				item.Reason = safeReason(cfg, fmt.Errorf("cannot update the Codex model catalog at %s: generated catalog is invalid: %v", data.deferredCatalogPath, err))
				item.Files = append([]string{data.deferredCatalogPath}, templateDesiredFiles(data)...)
				result.Targets = append(result.Targets, item)
				emitProgress(opts, ApplyProgress{Tool: tool, Phase: item.Status, Reason: item.Reason})
				continue
			}
			entries = append(entries, fileTransactionEntry{path: data.deferredCatalogPath, text: rendered, newMode: 0o600})
		}
		for _, path := range data.desiredOrder {
			entries = append(entries, data.desired[path])
		}
		if len(entries) == 0 {
			item.Status = "unchanged"
			result.Targets = append(result.Targets, item)
			emitProgress(opts, ApplyProgress{Tool: tool, Phase: "unchanged"})
			continue
		}
		outcome := applyToolEntries(cfg, tool, entries, opts.Progress)
		item.Status = outcome.status
		item.Reason = outcome.reason
		item.RestoreFailedFiles = outcome.restoreFailed
		item.Files = outcome.files
		result.Targets = append(result.Targets, item)
		emitProgress(opts, ApplyProgress{Tool: tool, Phase: outcome.status, Reason: outcome.reason})
	}
	return result
}

type toolApplyOutcome struct {
	status        string
	reason        string
	restoreFailed []string
	files         []string
}

func safeReason(cfg Config, cause error) string {
	if cause == nil {
		return ""
	}
	text := cause.Error()
	if cfg.APIKey != "" {
		text = strings.ReplaceAll(text, cfg.APIKey, "***")
	}
	return text
}

func templateDesiredFiles(data *toolPlanData) []string {
	files := make([]string, 0, len(data.desiredOrder))
	for _, path := range data.desiredOrder {
		files = append(files, path)
	}
	return files
}

func applyToolEntries(cfg Config, tool string, entries []fileTransactionEntry, progress func(ApplyProgress)) toolApplyOutcome {
	renderer := NewRenderer(cfg)
	if cfg.FileRename != nil {
		renderer.fileRename = cfg.FileRename
	}
	rename := renderer.fileRename
	if rename == nil {
		rename = os.Rename
	}
	files := make([]string, 0, len(entries))
	for _, entry := range entries {
		files = append(files, entry.path)
	}
	staged, err := renderer.stageFileGroup(entries)
	if err != nil {
		reason := safeReason(cfg, err)
		return toolApplyOutcome{status: "unwritten", reason: reason, files: files}
	}
	if len(staged) == 0 {
		return toolApplyOutcome{status: "unchanged", files: files}
	}
	committed := make([]stagedFileTransaction, 0, len(staged))
	abort := func(cause error, remainingFrom int, failedPath string) toolApplyOutcome {
		for index := remainingFrom; index < len(staged); index++ {
			_ = os.Remove(staged[index].tmpName)
		}
		restoreFailed := restoreCommittedFiles(committed, rename)
		reason := safeReason(cfg, cause)
		if restoreFailed == nil {
			restoreFailed = []string{}
		}
		status := "recovered"
		if len(committed) == 0 {
			status = "unwritten"
			restoreFailed = nil
		} else if len(restoreFailed) > 0 {
			status = "restore_failed"
		}
		return toolApplyOutcome{status: status, reason: reason, restoreFailed: restoreFailed, files: files}
	}
	for index := range staged {
		item := staged[index]
		if progress != nil {
			progress(ApplyProgress{Tool: tool, Phase: "writing", Path: item.entry.path})
		}
		if info, statErr := os.Lstat(item.entry.path); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
				return abort(fmt.Errorf("refusing to replace unsafe target %s", item.entry.path), index, item.entry.path)
			}
		} else if !os.IsNotExist(statErr) {
			return abort(statErr, index, item.entry.path)
		}
		if err := rename(item.tmpName, item.entry.path); err != nil {
			_ = os.Remove(item.tmpName)
			return abort(err, index+1, item.entry.path)
		}
		committed = append(committed, item)
		if progress != nil {
			progress(ApplyProgress{Tool: tool, Phase: "verifying", Path: item.entry.path})
		}
		readBack, readErr := os.ReadFile(item.entry.path)
		if readErr != nil {
			return abort(fmt.Errorf("readback failed for %s: %v", item.entry.path, readErr), index+1, item.entry.path)
		}
		if string(readBack) != item.entry.text {
			return abort(fmt.Errorf("readback mismatch for %s", item.entry.path), index+1, item.entry.path)
		}
	}
	return toolApplyOutcome{status: "written", files: files}
}

func restoreCommittedFiles(committed []stagedFileTransaction, rename func(oldPath, newPath string) error) []string {
	var failed []string
	for index := len(committed) - 1; index >= 0; index-- {
		item := committed[index]
		var err error
		if item.existed {
			err = restoreFileAtomicallyWithRename(item.entry.path, item.oldText, item.oldMode, rename)
		} else {
			err = os.Remove(item.entry.path)
			if os.IsNotExist(err) {
				err = nil
			}
		}
		if err != nil {
			failed = append(failed, item.entry.path)
		}
	}
	return failed
}

// ---- diff summary ----

type diffAcc struct {
	rows     []DiffRow
	added    int
	updated  int
	removed  int
	retained int
	total    int
	cfg      Config
	tool     string
	limit    int
}

const diffRowLimit = 80

func computeDiffRows(cfg Config, tool, path, oldText, newText string) ([]DiffRow, int, int, int, int, int) {
	var oldValue, newValue any
	switch {
	case strings.HasSuffix(path, ".toml"):
		oldValue = parseTOMLForDiff(oldText)
		newValue = parseTOMLForDiff(newText)
	case strings.HasSuffix(path, ".json") || tool == "claude":
		oldValue = parseJSONForDiff(oldText)
		newValue = parseJSONForDiff(newText)
	default:
		oldValue = parseYAMLForDiff(oldText)
		newValue = parseYAMLForDiff(newText)
	}
	acc := &diffAcc{cfg: cfg, tool: tool, limit: diffRowLimit}
	diffValues(oldValue, newValue, nil, "", acc)
	unlisted := acc.total - len(acc.rows)
	if unlisted < 0 {
		unlisted = 0
	}
	return acc.rows, acc.added, acc.updated, acc.removed, acc.retained, unlisted
}

func parseTOMLForDiff(text string) any {
	if strings.TrimSpace(text) == "" {
		return map[string]any{}
	}
	value, err := parseTOMLDocument(text)
	if err != nil {
		return nil
	}
	return value
}

func parseJSONForDiff(text string) any {
	if strings.TrimSpace(text) == "" {
		return NewMap()
	}
	value, err := parseJSONOrdered([]byte(text))
	if err != nil {
		return nil
	}
	return value
}

func parseYAMLForDiff(text string) any {
	if strings.TrimSpace(text) == "" {
		return []any{}
	}
	value, err := ensurePatchList(text)
	if err != nil {
		return nil
	}
	return value
}

func diffMapEntries(value any) ([]string, map[string]any, bool) {
	switch typed := value.(type) {
	case *Map:
		if typed == nil {
			return nil, map[string]any{}, true
		}
		out := make(map[string]any, typed.Len())
		for _, key := range typed.Keys() {
			item, _ := typed.Get(key)
			out[key] = item
		}
		return typed.Keys(), out, true
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		return keys, typed, true
	default:
		return nil, nil, false
	}
}

func diffSliceItems(value any) ([]any, bool) {
	switch typed := value.(type) {
	case []any:
		return typed, true
	case []map[string]any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = item
		}
		return out, true
	default:
		return nil, false
	}
}

func diffItemID(item any) string {
	if _, values, ok := diffMapEntries(item); ok {
		for _, key := range []string{"id", "slug", "name", "url", "model"} {
			if raw, exists := values[key]; exists {
				if text, ok := raw.(string); ok && strings.TrimSpace(text) != "" {
					return text
				}
			}
		}
	}
	return ""
}

func diffKindForNewEntry(path []string, item any) (string, bool) {
	if itemID := diffItemID(item); itemID != "" {
		for _, segment := range path {
			if segment == "models" {
				return "模型 " + itemID, true
			}
		}
		for _, segment := range path {
			if segment == "options" || segment == "modelPicker" {
				if _, values, ok := diffMapEntries(item); ok {
					if _, hasModel := values["model"]; hasModel {
						return "模型 " + itemID, true
					}
				}
			}
		}
		for _, segment := range path {
			if segment == "insert" || segment == "mcp_servers" || segment == "mcpServers" {
				name := itemID
				if _, values, ok := diffMapEntries(item); ok {
					if raw, exists := values["name"]; exists {
						if text, ok := raw.(string); ok && strings.TrimSpace(text) != "" {
							name = text
						}
					}
				}
				return "MCP " + name, true
			}
		}
	}
	return "", false
}

func diffValues(oldValue, newValue any, path []string, prefix string, acc *diffAcc) {
	oldKeys, oldMap, oldIsMap := diffMapEntries(oldValue)
	newKeys, newMap, newIsMap := diffMapEntries(newValue)
	if oldIsMap && newIsMap {
		seen := make(map[string]bool, len(newKeys)+len(oldKeys))
		keys := make([]string, 0, len(newKeys)+len(oldKeys))
		for _, key := range newKeys {
			seen[key] = true
			keys = append(keys, key)
		}
		for _, key := range oldKeys {
			if !seen[key] {
				keys = append(keys, key)
			}
		}
		for _, key := range keys {
			oldItem, hasOld := oldMap[key]
			newItem, hasNew := newMap[key]
			childPath := append(append([]string(nil), path...), key)
			childPrefix := prefix
			if len(path) > 0 && (path[len(path)-1] == "mcp_servers" || path[len(path)-1] == "mcpServers") {
				childPrefix = "MCP " + key
			} else if prefix == "" && (key == "providers" || key == Provider || key == "config" || key == "env" || key == "mcp_servers" || key == "mcpServers" || key == "headers") {
				childPrefix = ""
			}
			switch {
			case !hasOld && hasNew:
				if len(path) > 0 && (path[len(path)-1] == "mcp_servers" || path[len(path)-1] == "mcpServers") {
					diffNewSubtree(newItem, childPath, childPrefix, acc, key)
					continue
				}
				if label, ok := diffKindForNewEntry(childPath, newItem); ok {
					acc.addRow(DiffRow{Key: diffPathKey(childPath, ""), Kind: "add", Label: label})
					continue
				}
				diffNewSubtree(newItem, childPath, childPrefix, acc, key)
			case hasOld && !hasNew:
				acc.modRow(oldItem, newItem, childPath, childPrefix, key, true)
			default:
				diffValues(oldItem, newItem, childPath, childPrefix, acc)
			}
		}
		return
	}
	oldItems, oldIsSlice := diffSliceItems(oldValue)
	newItems, newIsSlice := diffSliceItems(newValue)
	if oldIsSlice && newIsSlice {
		if hasIdentifiedItems(oldItems) || hasIdentifiedItems(newItems) {
			oldByID := make(map[string]any)
			oldOrder := make([]string, 0, len(oldItems))
			for _, item := range oldItems {
				id := diffItemID(item)
				if id == "" {
					id = fmt.Sprintf("#%d", len(oldOrder))
				}
				oldByID[id] = item
				oldOrder = append(oldOrder, id)
			}
			seen := make(map[string]bool)
			for _, item := range newItems {
				id := diffItemID(item)
				if id == "" {
					id = fmt.Sprintf("#%d", len(oldOrder))
				}
				seen[id] = true
				childPrefix := prefix
				if label, ok := diffKindForNewEntry(path, item); ok {
					childPrefix = label
				}
				oldItem, exists := oldByID[id]
				if !exists {
					acc.addRow(DiffRow{Key: diffPathKey(append(append([]string(nil), path...), id), ""), Kind: "add", Label: childPrefix})
					continue
				}
				diffValues(oldItem, item, append(append([]string(nil), path...), id), childPrefix, acc)
			}
			for _, id := range oldOrder {
				if seen[id] {
					continue
				}
				childPrefix := prefix
				if label, ok := diffKindForNewEntry(path, oldByID[id]); ok {
					childPrefix = label
				}
				acc.modRow(oldByID[id], nil, path, childPrefix, id, true)
			}
			return
		}
	}
	if !oldIsMap && !oldIsSlice && (newIsMap || newIsSlice) {
		diffNewSubtree(newValue, path, prefix, acc, "")
		return
	}
	leafKey := ""
	if len(path) > 0 {
		leafKey = path[len(path)-1]
	}
	if (oldIsMap || oldIsSlice) && !newIsMap && !newIsSlice {
		acc.modRow(oldValue, nil, path, prefix, leafKey, true)
		return
	}
	if diffScalarsEqual(oldValue, newValue) {
		acc.retained++
		return
	}
	acc.modRow(oldValue, newValue, path, prefix, leafKey, false)
}

func hasIdentifiedItems(items []any) bool {
	for _, item := range items {
		if diffItemID(item) != "" {
			return true
		}
	}
	return false
}

func diffNewSubtree(newItem any, path []string, prefix string, acc *diffAcc, key string) {
	if key == "" && len(path) > 0 {
		key = path[len(path)-1]
	}
	if _, values, ok := diffMapEntries(newItem); ok {
		if len(values) == 0 {
			acc.addRow(DiffRow{Key: diffPathKey(path, key), Kind: "add", Label: diffLabel(path, prefix, key)})
			return
		}
		for _, childKey := range sortedMapKeys(values) {
			diffNewSubtree(values[childKey], append(append([]string(nil), path...), childKey), prefix, acc, childKey)
		}
		return
	}
	if items, ok := diffSliceItems(newItem); ok && len(items) > 0 {
		if label, identified := diffKindForNewEntry(path, newItem); identified {
			acc.addRow(DiffRow{Key: diffPathKey(path, key), Kind: "add", Label: label})
			return
		}
		for index, item := range items {
			entryPrefix := diffSliceItemPrefix(path, item, index)
			childPrefix := entryPrefix
			if prefix != "" {
				childPrefix = prefix + " · " + entryPrefix
			}
			diffNewSubtree(item, diffSliceItemPath(path, index), childPrefix, acc, key)
		}
		return
	}
	row := DiffRow{Key: diffPathKey(path, key), Kind: "add", Label: diffLabel(path, prefix, key)}
	envRef, secret := acc.secretMeta(key, nil, newItem)
	if secret {
		row.Secret = true
		row.EnvRef = envRef
	} else if isGatewayAddressKey(key) {
		row.New = acc.formatValue(key, newItem, nil)
	}
	acc.addRow(row)
}

func diffPathKey(path []string, key string) string {
	parts := append([]string(nil), path...)
	if key != "" && (len(parts) == 0 || parts[len(parts)-1] != key) {
		parts = append(parts, key)
	}
	return strings.Join(parts, ".")
}

func diffSliceItemPath(path []string, index int) []string {
	base := "item"
	if len(path) > 0 {
		base = path[len(path)-1]
	}
	out := append([]string(nil), path...)
	token := fmt.Sprintf("%s[%d]", base, index)
	if len(out) > 0 {
		out[len(out)-1] = token
	} else {
		out = append(out, token)
	}
	return out
}

func diffSliceItemPrefix(path []string, item any, index int) string {
	base := "item"
	if len(path) > 0 {
		base = path[len(path)-1]
	}
	id := ""
	if _, values, ok := diffMapEntries(item); ok {
		if raw, exists := values["model"]; exists {
			if text, ok := raw.(string); ok && strings.TrimSpace(text) != "" {
				id = text
			}
		}
	}
	if id == "" {
		return fmt.Sprintf("%s[%d]", base, index)
	}
	return fmt.Sprintf("%s[%d:%s]", base, index, id)
}

func sortedMapKeys(values map[string]any) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (acc *diffAcc) addRow(row DiffRow) {
	acc.added++
	acc.total++
	if len(acc.rows) < acc.limit {
		acc.rows = append(acc.rows, row)
	}
}

func (acc *diffAcc) modRow(oldItem, newItem any, path []string, prefix, key string, removed bool) {
	label := diffLabel(path, prefix, key)
	if _, _, isMap := diffMapEntries(oldItem); isMap {
		if label == "" {
			label = key
		}
	}
	kind := "mod"
	if removed {
		kind = "del"
	}
	row := DiffRow{Key: diffPathKey(path, key), Kind: kind, Label: label}
	envRef, secret := acc.secretMeta(key, oldItem, newItem)
	if secret {
		row.Secret = true
		row.EnvRef = envRef
	} else if isGatewayAddressKey(key) {
		row.Old = acc.formatValue(key, oldItem, nil)
		if !removed {
			row.New = acc.formatValue(key, newItem, nil)
		}
	}
	if removed {
		acc.removed++
	} else {
		acc.updated++
	}
	acc.total++
	if len(acc.rows) < acc.limit {
		acc.rows = append(acc.rows, row)
	}
}

func (acc *diffAcc) secretMeta(key string, oldItem, newItem any) (string, bool) {
	for _, item := range []any{oldItem, newItem} {
		if text, ok := item.(string); ok {
			trimmed := strings.TrimSpace(text)
			if trimmed == APIKeyEnv || trimmed == "$"+APIKeyEnv || trimmed == "${"+APIKeyEnv+"}" {
				return APIKeyEnv, true
			}
			if acc.cfg.APIKey != "" && strings.Contains(text, acc.cfg.APIKey) {
				return "", true
			}
		}
	}
	if isSecretDiffKey(key) {
		for _, item := range []any{oldItem, newItem} {
			if text, ok := item.(string); ok {
				trimmed := strings.TrimSpace(text)
				if trimmed == "" || trimmed == APIKeyEnv || trimmed == "$"+APIKeyEnv {
					continue
				}
				if isEnvReference(trimmed) {
					return APIKeyEnv, true
				}
			}
		}
		return "", true
	}
	return "", false
}

func isGatewayAddressKey(key string) bool {
	switch key {
	case "baseURL", "base_url", "ANTHROPIC_BASE_URL":
		return true
	}
	return false
}

func isEnvReference(value string) bool {
	return strings.HasPrefix(value, "$") || value == APIKeyEnv ||
		(strings.HasPrefix(value, "env:") || strings.HasPrefix(value, "ENV:"))
}

func isSecretDiffKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	switch lower {
	case "authorization", "proxy-authorization", "cookie", "x-api-key", "api-key", "api_key", "apikey",
		"anthropic_auth_token", "anthropic_api_key", "openai_api_key", "token", "auth_token", "bearer_token":
		return true
	}
	if strings.Contains(lower, "secret") || strings.Contains(lower, "password") {
		return true
	}
	if strings.Contains(lower, "token") && !strings.Contains(lower, "env") && !strings.Contains(lower, "limit") && !strings.Contains(lower, "max") {
		return true
	}
	if strings.HasSuffix(lower, "api_key") || strings.HasSuffix(lower, "api-key") {
		return true
	}
	return false
}

func (acc *diffAcc) formatValue(key string, value any, _ any) string {
	if value == nil {
		return ""
	}
	text := scalarText(value)
	if acc.cfg.APIKey != "" && strings.Contains(text, acc.cfg.APIKey) {
		return "凭据将更新（明文）"
	}
	text = redactURL(text)
	if strings.TrimSpace(text) == APIKeyEnv || strings.TrimSpace(text) == "$"+APIKeyEnv || strings.TrimSpace(text) == "${"+APIKeyEnv+"}" {
		return "引用环境变量 " + APIKeyEnv
	}
	runes := []rune(text)
	if len(runes) > 80 {
		text = string(runes[:77]) + "..."
	}
	return text
}

func scalarText(value any) string {
	switch typed := value.(type) {
	case *Map:
		return ""
	case map[string]any:
		return ""
	case []any:
		return ""
	case []map[string]any:
		return ""
	case string:
		return typed
	case json.Number:
		return string(typed)
	case bool:
		if typed {
			return "true"
		}
		return "false"
	case int:
		return strconv.Itoa(typed)
	case int64:
		return strconv.FormatInt(typed, 10)
	case float64:
		return strconv.FormatFloat(typed, 'f', -1, 64)
	default:
		return fmt.Sprintf("%v", typed)
	}
}

func diffScalarsEqual(left, right any) bool {
	return scalarText(left) == scalarText(right)
}

func diffLabel(path []string, prefix, key string) string {
	if prefix != "" && (key == "id" || key == "name" || key == "slug") {
		return prefix
	}
	if prefix != "" && len(path) > 0 {
		parent := path[len(path)-1]
		if (parent == "models" || parent == "options") && key != "models" && key != "options" {
			return prefix
		}
	}
	base := ""
	switch key {
	case "baseURL", "base_url", "ANTHROPIC_BASE_URL":
		base = "网关地址"
	case "apiKeyEnv", "env_key", "bearer_token_env_var":
		base = "密钥环境变量"
	case "ANTHROPIC_AUTH_TOKEN", "apiKey", "api_key", "Authorization", "authorization":
		base = "凭据"
	case "model_catalog_json":
		base = "模型目录"
	case "model_provider":
		base = "模型提供方"
	case "model_context_window":
		base = "上下文窗口"
	case "model", "agent-default-model":
		base = "默认模型"
	case "models":
		base = "模型"
	case "mcp_servers", "mcpServers", "insert":
		base = "MCP"
	case "contextWindow":
		base = "上下文窗口"
	case "maxTokens":
		base = "最大输出"
	case "input":
		base = "输入类型"
	case "url":
		base = "地址"
	case "headers":
		base = "请求头"
	case "type":
		base = "类型"
	case "api":
		base = "接口类型"
	}
	if base == "" {
		if len(path) > 0 {
			base = path[len(path)-1]
		} else {
			base = key
		}
	}
	if base == "" {
		return "配置"
	}
	if prefix != "" {
		return prefix + " · " + base
	}
	return base
}
