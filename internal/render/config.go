// Package render renders Magpie model and MCP configuration for DSH, Codex and
// Claude Code. It replaces scripts/render-config.py with the same idempotent,
// non-fatal contract: only entries owned by Magpie are added or updated;
// everything the user configured themselves is preserved.
package render

import (
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	Provider      = "magpie"
	APIKeyEnv     = "MAGPIE_API_KEY"
	WebSearch     = "magpie-web-search"
	ImageGen      = "magpie-image-gen"
	Vision        = "magpie-vision"
	Hub           = "magpie-hub"
	WebSearchPath = "/mcp/magpie/web-search"
	ImageGenPath  = "/mcp/magpie/image"
	VisionPath    = "/mcp/magpie/vision"
	HubPath       = "/mcp/magpie/hub"
	httpTimeout   = 10 * time.Second
	// WebModelsResponseBytes is the hard response cap the Milestone 2 Web
	// handler must apply. The legacy entry keeps the cap optional (see
	// Config.MaxModelsResponseBytes).
	WebModelsResponseBytes = 8 << 20
)

type MCPServer struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Title string `json:"title,omitempty"`
	Group string `json:"group,omitempty"`
}

var MCPServers = []MCPServer{
	{Name: WebSearch, Path: WebSearchPath},
	{Name: ImageGen, Path: ImageGenPath},
	{Name: Vision, Path: VisionPath},
	{Name: Hub, Path: HubPath},
}

var ClaudeAliases = []string{
	"ANTHROPIC_MODEL",
	"ANTHROPIC_DEFAULT_OPUS_MODEL",
	"ANTHROPIC_DEFAULT_SONNET_MODEL",
	"ANTHROPIC_DEFAULT_HAIKU_MODEL",
	"ANTHROPIC_DEFAULT_FABLE_MODEL",
}

// Config holds the renderer inputs. LoadConfig builds it from the process
// environment; tests construct it with an isolated HOME and httptest server.
type Config struct {
	BaseURL      string
	APIKey       string
	DefaultModel string
	Home         string
	DshHome      string
	CodexHome    string
	Stdout       io.Writer
	Stderr       io.Writer
	HTTPClient   *http.Client
	CodexPath    string
	Env          []string
	// MaxModelsResponseBytes optionally caps the /v1/models response body.
	// Zero means no fixed limit for the legacy entry; the Web handler must
	// set a hard limit (8 MiB).
	MaxModelsResponseBytes int64
	// SkipClaude makes the pass leave both Claude Code files untouched. The
	// Web startup path enables it because Claude keys are written in plaintext.
	SkipClaude bool
	// Context optionally bounds HTTP model discovery. Nil keeps the legacy
	// background-request behavior.
	Context context.Context
	// FileRename optionally replaces os.Rename for staged writes. Tests use it
	// to inject write failures; production leaves it nil.
	FileRename func(oldPath, newPath string) error
}

func envValue(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func newHTTPClient() *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	var clone *http.Transport
	if ok {
		clone = transport.Clone()
	} else {
		clone = &http.Transport{}
	}
	// Keep the legacy entry compatible with deployments that reach the gateway
	// through HTTP_PROXY/HTTPS_PROXY/NO_PROXY. The legacy renderer does not
	// follow redirects and enforces TLS >= 1.2.
	clone.Proxy = http.ProxyFromEnvironment
	clone.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{
		Timeout:   httpTimeout,
		Transport: clone,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// LoadConfig reads the same MAGPIE_* and HOME/DSH_HOME/CODEX_HOME variables as
// the previous Python renderer.
func LoadConfig() Config {
	base := strings.TrimRight(envValue("MAGPIE_BASE_URL"), "/")
	// Accept a base URL that already ends in /v1 as well as the gateway root.
	base = strings.TrimSuffix(base, "/v1")

	home := envValue("HOME")
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	dshHome := envValue("DSH_HOME")
	if dshHome == "" {
		dshHome = filepath.Join(home, ".dsh")
	}
	codexHome := envValue("CODEX_HOME")
	if codexHome == "" {
		codexHome = filepath.Join(home, ".codex")
	}
	codexPath, _ := exec.LookPath("codex")

	return Config{
		BaseURL:      base,
		APIKey:       envValue("MAGPIE_API_KEY"),
		DefaultModel: envValue("MAGPIE_DEFAULT_MODEL"),
		Home:         home,
		DshHome:      dshHome,
		CodexHome:    codexHome,
		Stdout:       os.Stdout,
		Stderr:       os.Stderr,
		HTTPClient:   newHTTPClient(),
		CodexPath:    codexPath,
		Env:          os.Environ(),
	}
}

func (c Config) homePath(parts ...string) string {
	all := append([]string{c.Home}, parts...)
	return filepath.Join(all...)
}

type selectionFlags struct {
	Models   bool
	MCP      bool
	Provider bool
}

type Renderer struct {
	cfg             Config
	fetched         []Model
	dshRefusedFiles map[string]bool
	fileRename      func(oldPath, newPath string) error
	warnings        []string
	// stepApplied is reset before each tool step and set at the step's
	// successful completion path (including an already-matching no-op pass).
	stepApplied bool
	// selection restricts which managed configuration sections a sync plan or
	// apply may touch. Legacy RunDetailed keeps both enabled.
	selection selectionFlags
	// tool identifies the current tool ("dsh", "codex", "claude") while
	// collecting structured sync plans and refusals.
	tool string
	// plan collects files, diffs, refusals and fingerprints in plan-only mode.
	// It is nil for legacy writes.
	plan *planCollector
	// forceDefaultModel makes sync preview/apply switch the DSH default model
	// even when the existing default belongs to another provider. Legacy
	// startup rendering leaves such defaults untouched.
	forceDefaultModel bool
	// modelsFetched records whether r.fetched is an authoritative gateway
	// model list (including a legal empty list) instead of a failed discovery.
	modelsFetched bool
	// previousModels is the last persisted sync models snapshot. It joins
	// explicit managed markers when deciding Codex/Claude entry ownership.
	previousModels []Model
	// overwriteUnmanaged removes Codex/Claude entries whose ownership cannot
	// be confirmed instead of preserving them.
	overwriteUnmanaged bool
	// unmanagedConflicts records fetched model IDs that were skipped because
	// an unmanaged entry with the same ID was preserved; such IDs must not be
	// persisted as managed snapshot IDs.
	unmanagedConflicts map[string]bool
	// defaultMissingWarned deduplicates the default-model missing warning.
	defaultMissingWarned bool
	// Dynamic MCP scope state. mcpDynamic is true when PlanInput supplied an
	// explicit server list (including an empty list); nil keeps fixed four behavior.
	mcpDynamic         bool
	mcpServers         []MCPServer
	mcpPreviousServers []MCPServer
	mcpManifest        map[string]MCPOwnedEntry
	mcpCleanup         map[string]bool
	mcpCandidates      []CleanupCandidate
	mcpOwnedOut        map[string]MCPOwnedEntry
}

func NewRenderer(cfg Config) *Renderer {
	if cfg.Stdout == nil {
		cfg.Stdout = io.Discard
	}
	if cfg.Stderr == nil {
		cfg.Stderr = io.Discard
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = newHTTPClient()
	}
	if cfg.Env == nil {
		cfg.Env = os.Environ()
	}
	return &Renderer{cfg: cfg, selection: selectionFlags{Models: true, MCP: true}}
}

func (r *Renderer) previousModelIDs() map[string]bool {
	if len(r.previousModels) == 0 {
		return nil
	}
	out := make(map[string]bool, len(r.previousModels))
	for _, model := range r.previousModels {
		if model.ID != "" {
			out[model.ID] = true
		}
	}
	return out
}

func (r *Renderer) recordUnmanagedConflict(id string) {
	if id == "" {
		return
	}
	if r.unmanagedConflicts == nil {
		r.unmanagedConflicts = make(map[string]bool)
	}
	r.unmanagedConflicts[id] = true
}

func (r *Renderer) recordUnmanagedModel(id string) {
	if r.plan == nil || r.plan.data == nil {
		return
	}
	if strings.TrimSpace(id) == "" {
		id = "(未命名条目)"
	}
	for _, existing := range r.plan.data.unmanaged {
		if existing == id {
			return
		}
	}
	r.plan.data.unmanaged = append(r.plan.data.unmanaged, id)
}

// Default model absence is a non-fatal warning: the model is not injected into
// any tool configuration, but existing configuration and startup remain valid.
const (
	DefaultModelMissingWarningPrefix = "default model "
	DefaultModelMissingWarningSuffix = " is not in the gateway model list; it was not added to the model configuration"
)

// IsDefaultModelMissingWarning reports whether a renderer warning is the
// non-fatal notice that the configured default model is absent upstream.
func IsDefaultModelMissingWarning(message string) bool {
	return strings.HasPrefix(message, DefaultModelMissingWarningPrefix) && strings.HasSuffix(message, DefaultModelMissingWarningSuffix)
}

func (r *Renderer) warnDefaultModelMissing() {
	if r.defaultMissingWarned || !r.modelsFetched || r.cfg.DefaultModel == "" {
		return
	}
	if defaultMeta(r.fetched, r.cfg.DefaultModel) != nil {
		return
	}
	r.defaultMissingWarned = true
	r.warnf("%s%s%s", DefaultModelMissingWarningPrefix, r.cfg.DefaultModel, DefaultModelMissingWarningSuffix)
}

func (r *Renderer) logf(format string, args ...any) {
	_, _ = io.WriteString(r.cfg.Stdout, "[magpie] "+sprintf(format, args...)+"\n")
}

func (r *Renderer) warnf(format string, args ...any) {
	message := sprintf(format, args...)
	r.warnings = append(r.warnings, message)
	_, _ = io.WriteString(r.cfg.Stderr, "[magpie] warning: "+message+"\n")
}
