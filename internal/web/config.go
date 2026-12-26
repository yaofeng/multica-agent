// Package web implements the local Multica Runtime administration service.
// It provides the admin entry point, overview, Multica connection/login/
// workspace/daemon management and the shared runtime lock/takeover gate;
// Magpie rendering and tool sync remain for later segments on the same server,
// session, CSRF and state primitives.
package web

import (
	"context"
	"crypto/x509"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	DefaultListenAddr       = ":8443"
	DefaultScheme           = "https"
	SchemeHTTP              = "http"
	SchemeHTTPS             = "https"
	DefaultDataDir          = "/var/lib/multica-web"
	DefaultDigestFile       = "/run/secrets/web_admin_digest"
	DefaultMasterKeyFile    = "/run/secrets/web_master"
	DefaultCertFile         = "/run/web-tls/admin.crt"
	DefaultKeyFile          = "/run/web-tls/admin.key"
	DefaultSessionIdle      = 30 * time.Minute
	DefaultSessionMax       = 8 * time.Hour
	DefaultPreSessionTTL    = 30 * time.Minute
	DefaultLoginWindow      = time.Minute
	DefaultLoginMaxAttempts = 5
	DefaultCLIProbeTimeout  = 2 * time.Second
	DefaultServerURL        = "https://multica.ai"
	DefaultLoginTimeout     = 60 * time.Second
	DefaultWorkspaceTimeout = 30 * time.Second
	DefaultStatusTimeout    = 10 * time.Second
	DefaultDaemonStopGrace  = 10 * time.Second
	DefaultDaemonStartGrace = 500 * time.Millisecond
	DefaultMagpieTimeout    = 10 * time.Second
	// MaxMagpieTimeout keeps server-side Magpie requests clearly below the
	// frontend's 20s request wait so a raised override cannot make the page
	// time out before the server reports a failure.
	MaxMagpieTimeout = 15 * time.Second
)

// Config holds all paths, timeouts and injectable dependencies of the web
// service. LoadConfig builds it from the process environment.
type Config struct {
	ListenAddr       string
	Scheme           string
	DataDir          string
	CertFile         string
	KeyFile          string
	AdminDigestFile  string
	MasterKeyFile    string
	StateFile        string
	Home             string
	Profile          string
	DeviceName       string
	DefaultWorkspace string
	WorkspacesRoot   string
	ServerURL        string
	AllowedTargets   []string
	AllowedHosts     []string
	MagpieCAFile     string
	MagpieRootCAs    *x509.CertPool
	// MagpieSystemRootCAs overrides x509.SystemCertPool for tests; nil in
	// production.
	MagpieSystemRootCAs func() (*x509.CertPool, error)
	MulticaCLI          string
	PATSecretFile       string
	TempRoot            string
	CodexWrapperPath    string
	DSHWrapperPath      string
	MagpieKeySocketPath string

	Env           func(string) string
	Environ       func() []string
	ResolveHostIP func(host string) ([]string, error)
	DialProxy     func(ctx context.Context, network, addr string) (net.Conn, error)

	SessionIdle      time.Duration
	SessionMax       time.Duration
	PreSessionTTL    time.Duration
	LoginWindow      time.Duration
	LoginMaxAttempts int
	CLIProbeTimeout  time.Duration
	LoginTimeout     time.Duration
	WorkspaceTimeout time.Duration
	StatusTimeout    time.Duration
	DaemonStopGrace  time.Duration
	DaemonStartGrace time.Duration
	MagpieTimeout    time.Duration

	Now       func() time.Time
	StartedAt time.Time
	Stdout    io.Writer
	Stderr    io.Writer

	LookPath    func(string) (string, error)
	RunCommand  func(context.Context, string, ...string) ([]byte, error)
	AccessCheck func(string) error
	ReadFile    func(string) ([]byte, error)
	Hostname    func() (string, error)
	Getwd       func() (string, error)
	Username    func() string
}

func envValue(name string) string {
	return strings.TrimSpace(os.Getenv(name))
}

func envDuration(name string, fallback time.Duration) time.Duration {
	raw := envValue(name)
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return fallback
	}
	return parsed
}

// envBoundedDuration accepts a positive override only up to maximum. The
// session idle and absolute limits are part of the acceptance contract, so a
// production override may shorten but never extend them.
func envBoundedDuration(name string, fallback, maximum time.Duration) time.Duration {
	raw := envValue(name)
	if raw == "" {
		return fallback
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 || parsed > maximum {
		return fallback
	}
	return parsed
}

// LoadConfig reads the MULTICA_WEB_* variables plus the existing runtime
// variables used by the overview.
func LoadConfig() Config {
	dataDir := envValue("MULTICA_WEB_DATA_DIR")
	if dataDir == "" {
		dataDir = DefaultDataDir
	}
	certFile := envValue("MULTICA_WEB_CERT_FILE")
	if certFile == "" {
		certFile = DefaultCertFile
	}
	keyFile := envValue("MULTICA_WEB_KEY_FILE")
	if keyFile == "" {
		keyFile = DefaultKeyFile
	}
	digestFile := envValue("MULTICA_WEB_ADMIN_DIGEST_FILE")
	if digestFile == "" {
		digestFile = DefaultDigestFile
	}
	masterKeyFile := envValue("MULTICA_WEB_MASTER_KEY_FILE")
	if masterKeyFile == "" {
		masterKeyFile = DefaultMasterKeyFile
	}
	stateFile := envValue("MULTICA_WEB_STATE_FILE")
	if stateFile == "" {
		stateFile = filepath.Join(dataDir, "state.json")
	}
	home := envValue("HOME")
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	listen := envValue("MULTICA_WEB_LISTEN")
	if listen == "" {
		listen = DefaultListenAddr
	}
	profile := envValue("MULTICA_PROFILE")
	if profile == "" {
		profile = "main"
	}
	device := envValue("MULTICA_DAEMON_DEVICE_NAME")
	if device == "" {
		device = "multica-docker"
	}
	workspacesRoot := envValue("MULTICA_WORKSPACES_ROOT")
	if workspacesRoot == "" {
		workspacesRoot = "/workspace/.multica-runs"
	}
	serverURL := envValue("MULTICA_SERVER_URL")
	if serverURL == "" {
		serverURL = DefaultServerURL
	}
	patSecret := envValue("MULTICA_TOKEN_FILE")
	if patSecret == "" {
		patSecret = RuntimePATSecretPath
	}
	cliPath := envValue("MULTICA_CLI_PATH")
	var allowedTargets []string
	if raw := envValue("MULTICA_WEB_ALLOWED_TARGETS"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				allowedTargets = append(allowedTargets, trimmed)
			}
		}
	}
	var allowedHosts []string
	if raw := envValue("MULTICA_WEB_ALLOWED_HOSTS"); raw != "" {
		for _, part := range strings.Split(raw, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				allowedHosts = append(allowedHosts, trimmed)
			}
		}
	}
	scheme := strings.ToLower(envValue("MULTICA_WEB_SCHEME"))
	if scheme == "" {
		scheme = DefaultScheme
	}
	now := time.Now
	return Config{
		ListenAddr:       listen,
		Scheme:           scheme,
		DataDir:          dataDir,
		CertFile:         certFile,
		KeyFile:          keyFile,
		AdminDigestFile:  digestFile,
		MasterKeyFile:    masterKeyFile,
		StateFile:        stateFile,
		Home:             home,
		Profile:          profile,
		DeviceName:       device,
		DefaultWorkspace: envValue("MULTICA_WORKSPACE"),
		WorkspacesRoot:   workspacesRoot,
		ServerURL:        serverURL,
		AllowedTargets:   allowedTargets,
		AllowedHosts:     allowedHosts,
		MagpieCAFile:     envValue("MULTICA_WEB_MAGPIE_CA_FILE"),
		MulticaCLI:       cliPath,
		PATSecretFile:    patSecret,
		Env:              os.Getenv,
		Environ:          os.Environ,
		SessionIdle:      envBoundedDuration("MULTICA_WEB_SESSION_IDLE", DefaultSessionIdle, DefaultSessionIdle),
		SessionMax:       envBoundedDuration("MULTICA_WEB_SESSION_MAX", DefaultSessionMax, DefaultSessionMax),
		PreSessionTTL:    envDuration("MULTICA_WEB_PRE_SESSION_TTL", DefaultPreSessionTTL),
		LoginWindow:      DefaultLoginWindow,
		LoginMaxAttempts: DefaultLoginMaxAttempts,
		CLIProbeTimeout:  envDuration("MULTICA_WEB_CLI_TIMEOUT", DefaultCLIProbeTimeout),
		LoginTimeout:     envDuration("MULTICA_WEB_LOGIN_TIMEOUT", DefaultLoginTimeout),
		WorkspaceTimeout: envDuration("MULTICA_WEB_WORKSPACE_TIMEOUT", DefaultWorkspaceTimeout),
		StatusTimeout:    envDuration("MULTICA_WEB_STATUS_TIMEOUT", DefaultStatusTimeout),
		DaemonStopGrace:  envDuration("MULTICA_WEB_DAEMON_STOP_GRACE", DefaultDaemonStopGrace),
		DaemonStartGrace: envDuration("MULTICA_WEB_DAEMON_START_GRACE", DefaultDaemonStartGrace),
		MagpieTimeout:    envBoundedDuration("MULTICA_WEB_MAGPIE_TIMEOUT", DefaultMagpieTimeout, MaxMagpieTimeout),
		Now:              now,
		StartedAt:        now(),
		Stdout:           os.Stdout,
		Stderr:           os.Stderr,
	}
}

func (c Config) withDefaults() Config {
	if c.ListenAddr == "" {
		c.ListenAddr = DefaultListenAddr
	}
	c.Scheme = strings.ToLower(strings.TrimSpace(c.Scheme))
	if c.Scheme == "" {
		c.Scheme = DefaultScheme
	}
	if c.DataDir == "" {
		c.DataDir = DefaultDataDir
	}
	if c.CertFile == "" {
		c.CertFile = DefaultCertFile
	}
	if c.KeyFile == "" {
		c.KeyFile = DefaultKeyFile
	}
	if c.AdminDigestFile == "" {
		c.AdminDigestFile = DefaultDigestFile
	}
	if c.MasterKeyFile == "" {
		c.MasterKeyFile = DefaultMasterKeyFile
	}
	if c.StateFile == "" {
		c.StateFile = filepath.Join(c.DataDir, "state.json")
	}
	if c.Home == "" {
		if home, err := os.UserHomeDir(); err == nil {
			c.Home = home
		}
	}
	if c.Profile == "" {
		c.Profile = "main"
	}
	if c.DeviceName == "" {
		c.DeviceName = "multica-docker"
	}
	if c.WorkspacesRoot == "" {
		c.WorkspacesRoot = filepath.Join(c.Home, "workspace", ".multica-runs")
	}
	if c.ServerURL == "" {
		c.ServerURL = DefaultServerURL
	}
	if c.PATSecretFile == "" {
		c.PATSecretFile = RuntimePATSecretPath
	}
	if c.CodexWrapperPath == "" {
		c.CodexWrapperPath = DefaultCodexWrapperPath
	}
	if c.DSHWrapperPath == "" {
		c.DSHWrapperPath = DefaultDSHWrapperPath
	}
	if c.SessionIdle <= 0 {
		c.SessionIdle = DefaultSessionIdle
	}
	if c.SessionMax <= 0 {
		c.SessionMax = DefaultSessionMax
	}
	if c.PreSessionTTL <= 0 {
		c.PreSessionTTL = DefaultPreSessionTTL
	}
	if c.LoginWindow <= 0 {
		c.LoginWindow = DefaultLoginWindow
	}
	if c.LoginMaxAttempts <= 0 {
		c.LoginMaxAttempts = DefaultLoginMaxAttempts
	}
	if c.CLIProbeTimeout <= 0 {
		c.CLIProbeTimeout = DefaultCLIProbeTimeout
	}
	if c.LoginTimeout <= 0 {
		c.LoginTimeout = DefaultLoginTimeout
	}
	if c.WorkspaceTimeout <= 0 {
		c.WorkspaceTimeout = DefaultWorkspaceTimeout
	}
	if c.StatusTimeout <= 0 {
		c.StatusTimeout = DefaultStatusTimeout
	}
	if c.DaemonStopGrace <= 0 {
		c.DaemonStopGrace = DefaultDaemonStopGrace
	}
	if c.DaemonStartGrace <= 0 {
		c.DaemonStartGrace = DefaultDaemonStartGrace
	}
	if c.MagpieTimeout <= 0 {
		c.MagpieTimeout = DefaultMagpieTimeout
	}
	if c.Env == nil {
		c.Env = os.Getenv
	}
	if c.Environ == nil {
		c.Environ = os.Environ
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.StartedAt.IsZero() {
		c.StartedAt = c.Now()
	}
	if c.Stdout == nil {
		c.Stdout = io.Discard
	}
	if c.Stderr == nil {
		c.Stderr = io.Discard
	}
	if c.LookPath == nil {
		c.LookPath = exec.LookPath
	}
	if c.RunCommand == nil {
		c.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			// Probe with a minimal fixed environment so credentials, proxy
			// settings or other host variables never reach a CLI version check.
			cmd.Env = []string{
				"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
				"LC_ALL=C",
				"LANG=C",
			}
			// RunCommand is only used for version probes; ignore stderr so
			// diagnostics cannot be mistaken for version output.
			return cmd.Output()
		}
	}
	if c.ReadFile == nil {
		c.ReadFile = os.ReadFile
	}
	if c.Hostname == nil {
		c.Hostname = os.Hostname
	}
	if c.Getwd == nil {
		c.Getwd = os.Getwd
	}
	if c.Username == nil {
		c.Username = defaultUsername
	}
	return c
}
