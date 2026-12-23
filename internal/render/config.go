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
	Name string
	Path string
}

var MCPServers = []MCPServer{
	{WebSearch, WebSearchPath},
	{ImageGen, ImageGenPath},
	{Vision, VisionPath},
	{Hub, HubPath},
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
	Models bool
	MCP    bool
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

func (r *Renderer) logf(format string, args ...any) {
	_, _ = io.WriteString(r.cfg.Stdout, "[magpie] "+sprintf(format, args...)+"\n")
}

func (r *Renderer) warnf(format string, args ...any) {
	message := sprintf(format, args...)
	r.warnings = append(r.warnings, message)
	_, _ = io.WriteString(r.cfg.Stderr, "[magpie] warning: "+message+"\n")
}
