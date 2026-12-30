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
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	DefaultListenAddr           = ":8443"
	DefaultScheme               = "https"
	NativeDefaultListenAddr     = "127.0.0.1:18443"
	SchemeHTTP                  = "http"
	SchemeHTTPS                 = "https"
	DefaultDataDir              = "/var/lib/multica-web"
	DefaultDigestFile           = "/run/secrets/web_admin_digest"
	DefaultMasterKeyFile        = "/run/secrets/web_master"
	DefaultCertFile             = "/run/web-tls/admin.crt"
	DefaultKeyFile              = "/run/web-tls/admin.key"
	DefaultDaemonBackend        = "child"
	DaemonBackendChild          = "child"
	DaemonBackendSystemd        = "systemd"
	DefaultSystemctl            = "systemctl"
	DefaultCLIDownloadBase      = "https://github.com/multica-ai/multica/releases/download"
	DefaultSessionIdle          = 30 * time.Minute
	DefaultSessionMax           = 8 * time.Hour
	DefaultPreSessionTTL        = 30 * time.Minute
	DefaultLoginWindow          = time.Minute
	DefaultLoginMaxAttempts     = 5
	DefaultCLIProbeTimeout      = 2 * time.Second
	DefaultServerURL            = "https://multica.ai"
	DefaultLoginTimeout         = 60 * time.Second
	DefaultWorkspaceTimeout     = 30 * time.Second
	DefaultStatusTimeout        = 10 * time.Second
	DefaultDaemonStopGrace      = 10 * time.Second
	DefaultDaemonStartGrace     = 500 * time.Millisecond
	DefaultMagpieTimeout        = 10 * time.Second
	DefaultHarnessDir           = "/home/ubuntu/.local/share/multica-harness"
	DefaultHarnessImageDir      = "/opt/multica-harness/initial"
	DefaultHarnessRegistry      = "https://registry.npmmirror.com"
	DefaultHarnessTimeout       = 20 * time.Second
	DefaultWebServiceUnit       = "multica-web.service"
	DefaultUpdateInterval       = time.Hour
	DefaultUpdateRetryDelay     = time.Minute
	DefaultUpdateRequestTimeout = 10 * time.Second
	DefaultUpdateMaxRetries     = 3
	DefaultUpgradeVerifyTimeout = 20 * time.Second
	DefaultUpgradeVerifyPoll    = 500 * time.Millisecond
	MaxReleasePayloadBytes      = 1 << 20
	MaxUpgradeArchiveBytes      = 256 << 20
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

	// NativeMode enables host-native standalone deployment defaults. The zero
	// value keeps the existing container Web mode behavior unchanged.
	NativeMode         bool
	DaemonBackend      string
	DaemonUnit         string
	Systemctl          string
	DaemonEnvFile      string
	CLIInstallDir      string
	CLIOfflineDir      string
	CLIDownloadBaseURL string
	// CLITrustedSHA256 maps a verified CLI version to its trusted binary
	// SHA-256. When a version has an entry, installs must match it.
	CLITrustedSHA256 map[string]string
	StandaloneLibDir string
	WebServiceUnit   string

	// Version display and GitHub Release update detection. Version overrides
	// BuildVersion for tests; an empty value falls back to the ldflags-injected
	// BuildVersion.
	Version                string
	ReleaseAPIURL          string
	ReleaseDownloadBaseURL string
	UpdateHTTPClient       *http.Client
	UpdateInterval         time.Duration
	UpdateRetryDelay       time.Duration
	UpdateMaxRetries       int
	UpdateRequestTimeout   time.Duration
	UpgradePlatformOS      string
	UpgradePlatformArch    string
	Executable             func() (string, error)

	// Harness manages the user-level CLI versions and configuration summary.
	HarnessDir         string
	HarnessImageDir    string
	HarnessRegistry    string
	HarnessStartupFile string
	ContainerInitFile  string
	HarnessHTTPClient  *http.Client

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

func envTrue(name string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func nativeModeFromEnv() bool {
	if envTrue("MULTICA_NATIVE_MODE") {
		return true
	}
	return strings.EqualFold(envValue("MULTICA_DEPLOY_MODE"), "native")
}

func userHomeDir() string {
	if home := envValue("HOME"); home != "" {
		return home
	}
	if resolved, err := os.UserHomeDir(); err == nil {
		return resolved
	}
	return ""
}

func nativeConfigPaths(home string) (dataDir, certFile, keyFile, digestFile, masterKeyFile string) {
	dataDir = filepath.Join(home, ".local", "share", "multica-web")
	configDir := filepath.Join(home, ".config", "multica-web")
	certFile = filepath.Join(configDir, "tls", "admin.crt")
	keyFile = filepath.Join(configDir, "tls", "admin.key")
	digestFile = filepath.Join(configDir, "secrets", "web_admin_digest")
	masterKeyFile = filepath.Join(configDir, "secrets", "web_master")
	return
}

func defaultDaemonUnit(profile string) string {
	return "multica-daemon@" + NormalizeRuntimeProfile(profile) + ".service"
}

func defaultDeviceNameFor(native bool) string {
	if !native {
		return "multica-docker"
	}
	if host, err := os.Hostname(); err == nil && strings.TrimSpace(host) != "" {
		return strings.TrimSpace(host)
	}
	return "multica-web"
}

func defaultWorkspacesRootFor(home string, native bool) string {
	if native {
		return filepath.Join(home, ".multica-runs")
	}
	return "/workspace/.multica-runs"
}

func defaultCodexWrapperPathFor(home string, native bool) string {
	if native {
		return filepath.Join(home, ".local", "bin", "multica-codex-wrapper")
	}
	return DefaultCodexWrapperPath
}

func defaultDSHWrapperPathFor(home string, native bool) string {
	if native {
		return filepath.Join(home, ".local", "bin", "multica-dsh-wrapper")
	}
	return DefaultDSHWrapperPath
}

func (c Config) daemonBackend() string {
	backend := strings.ToLower(strings.TrimSpace(c.DaemonBackend))
	if backend == DaemonBackendSystemd {
		return DaemonBackendSystemd
	}
	if backend == DaemonBackendChild {
		return DaemonBackendChild
	}
	if c.NativeMode {
		return DaemonBackendSystemd
	}
	return DaemonBackendChild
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
// variables used by the overview. MULTICA_NATIVE_MODE=1 (or
// MULTICA_DEPLOY_MODE=native) selects native standalone defaults; without it
// the existing container Web defaults are kept unchanged.
func LoadConfig() Config {
	native := nativeModeFromEnv()
	home := userHomeDir()
	nativeDataDir, nativeCertFile, nativeKeyFile, nativeDigestFile, nativeMasterKeyFile := nativeConfigPaths(home)

	dataDir := envValue("MULTICA_WEB_DATA_DIR")
	if dataDir == "" {
		if native {
			dataDir = nativeDataDir
		} else {
			dataDir = DefaultDataDir
		}
	}
	certFile := envValue("MULTICA_WEB_CERT_FILE")
	if certFile == "" {
		if native {
			certFile = nativeCertFile
		} else {
			certFile = DefaultCertFile
		}
	}
	keyFile := envValue("MULTICA_WEB_KEY_FILE")
	if keyFile == "" {
		if native {
			keyFile = nativeKeyFile
		} else {
			keyFile = DefaultKeyFile
		}
	}
	digestFile := envValue("MULTICA_WEB_ADMIN_DIGEST_FILE")
	if digestFile == "" {
		if native {
			digestFile = nativeDigestFile
		} else {
			digestFile = DefaultDigestFile
		}
	}
	masterKeyFile := envValue("MULTICA_WEB_MASTER_KEY_FILE")
	if masterKeyFile == "" {
		if native {
			masterKeyFile = nativeMasterKeyFile
		} else {
			masterKeyFile = DefaultMasterKeyFile
		}
	}
	stateFile := envValue("MULTICA_WEB_STATE_FILE")
	if stateFile == "" {
		stateFile = filepath.Join(dataDir, "state.json")
	}
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	listen := envValue("MULTICA_WEB_LISTEN")
	if listen == "" {
		if native {
			listen = NativeDefaultListenAddr
		} else {
			listen = DefaultListenAddr
		}
	}
	profile := envValue("MULTICA_PROFILE")
	if profile == "" {
		profile = "main"
	}
	device := envValue("MULTICA_DAEMON_DEVICE_NAME")
	if device == "" {
		device = defaultDeviceNameFor(native)
	}
	workspacesRoot := envValue("MULTICA_WORKSPACES_ROOT")
	if workspacesRoot == "" {
		workspacesRoot = defaultWorkspacesRootFor(home, native)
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
		if native {
			scheme = SchemeHTTP
		} else {
			scheme = DefaultScheme
		}
	}
	backend := envValue("MULTICA_DAEMON_BACKEND")
	if backend == "" {
		if native {
			backend = DaemonBackendSystemd
		} else {
			backend = DaemonBackendChild
		}
	}
	daemonUnit := envValue("MULTICA_DAEMON_UNIT")
	if daemonUnit == "" && native {
		daemonUnit = defaultDaemonUnit(profile)
	}
	daemonEnvFile := envValue("MULTICA_DAEMON_ENV_FILE")
	if daemonEnvFile == "" && native {
		daemonEnvFile = filepath.Join(home, ".config", "multica-web", "daemon.env")
	}
	cliInstallDir := envValue("MULTICA_CLI_INSTALL_DIR")
	if cliInstallDir == "" {
		cliInstallDir = filepath.Join(home, ".local", "bin")
	}
	codexWrapper := envValue("MULTICA_CODEX_WRAPPER_PATH")
	if codexWrapper == "" {
		codexWrapper = defaultCodexWrapperPathFor(home, native)
	}
	dshWrapper := envValue("MULTICA_DSH_WRAPPER_PATH")
	if dshWrapper == "" {
		dshWrapper = defaultDSHWrapperPathFor(home, native)
	}
	downloadBase := envValue("MULTICA_CLI_DOWNLOAD_BASE_URL")
	if downloadBase == "" {
		downloadBase = DefaultCLIDownloadBase
	}
	harnessDir := envValue("MULTICA_HARNESS_DIR")
	if harnessDir == "" {
		if native {
			harnessDir = filepath.Join(home, ".local", "share", "multica-harness")
		} else {
			harnessDir = DefaultHarnessDir
		}
	}
	harnessImageDir := envValue("MULTICA_HARNESS_IMAGE_DIR")
	if harnessImageDir == "" {
		harnessImageDir = DefaultHarnessImageDir
	}
	harnessRegistry := envValue("MULTICA_HARNESS_REGISTRY")
	if harnessRegistry == "" {
		harnessRegistry = envValue("NPM_CONFIG_REGISTRY")
	}
	if harnessRegistry == "" {
		harnessRegistry = DefaultHarnessRegistry
	}
	harnessStartupFile := envValue("MULTICA_HARNESS_STARTUP_FILE")
	if harnessStartupFile == "" {
		harnessStartupFile = filepath.Join(dataDir, "harness-startup.json")
	}
	containerInitFile := envValue("MULTICA_CONTAINER_INIT_FILE")
	if containerInitFile == "" {
		containerInitFile = filepath.Join(home, ".local", "state", "multica-runtime", "container-init.json")
	}
	now := time.Now
	return Config{
		ListenAddr:         listen,
		Scheme:             scheme,
		DataDir:            dataDir,
		CertFile:           certFile,
		KeyFile:            keyFile,
		AdminDigestFile:    digestFile,
		MasterKeyFile:      masterKeyFile,
		StateFile:          stateFile,
		Home:               home,
		Profile:            profile,
		DeviceName:         device,
		DefaultWorkspace:   envValue("MULTICA_WORKSPACE"),
		WorkspacesRoot:     workspacesRoot,
		ServerURL:          serverURL,
		AllowedTargets:     allowedTargets,
		AllowedHosts:       allowedHosts,
		MagpieCAFile:       envValue("MULTICA_WEB_MAGPIE_CA_FILE"),
		MulticaCLI:         cliPath,
		PATSecretFile:      patSecret,
		CodexWrapperPath:   codexWrapper,
		DSHWrapperPath:     dshWrapper,
		NativeMode:         native,
		DaemonBackend:      backend,
		DaemonUnit:         daemonUnit,
		Systemctl:          envValue("MULTICA_SYSTEMCTL"),
		DaemonEnvFile:      daemonEnvFile,
		CLIInstallDir:      cliInstallDir,
		CLIOfflineDir:      envValue("MULTICA_CLI_OFFLINE_DIR"),
		CLIDownloadBaseURL: downloadBase,
		CLITrustedSHA256:   parseCLITrustedSHA256(envValue("MULTICA_CLI_TRUSTED_SHA256")),
		HarnessDir:         harnessDir,
		HarnessImageDir:    harnessImageDir,
		HarnessRegistry:    harnessRegistry,
		HarnessStartupFile: harnessStartupFile,
		ContainerInitFile:  containerInitFile,
		Env:                os.Getenv,
		Environ:            os.Environ,
		SessionIdle:        envBoundedDuration("MULTICA_WEB_SESSION_IDLE", DefaultSessionIdle, DefaultSessionIdle),
		SessionMax:         envBoundedDuration("MULTICA_WEB_SESSION_MAX", DefaultSessionMax, DefaultSessionMax),
		PreSessionTTL:      envDuration("MULTICA_WEB_PRE_SESSION_TTL", DefaultPreSessionTTL),
		LoginWindow:        DefaultLoginWindow,
		LoginMaxAttempts:   DefaultLoginMaxAttempts,
		CLIProbeTimeout:    envDuration("MULTICA_WEB_CLI_TIMEOUT", DefaultCLIProbeTimeout),
		LoginTimeout:       envDuration("MULTICA_WEB_LOGIN_TIMEOUT", DefaultLoginTimeout),
		WorkspaceTimeout:   envDuration("MULTICA_WEB_WORKSPACE_TIMEOUT", DefaultWorkspaceTimeout),
		StatusTimeout:      envDuration("MULTICA_WEB_STATUS_TIMEOUT", DefaultStatusTimeout),
		DaemonStopGrace:    envDuration("MULTICA_WEB_DAEMON_STOP_GRACE", DefaultDaemonStopGrace),
		DaemonStartGrace:   envDuration("MULTICA_WEB_DAEMON_START_GRACE", DefaultDaemonStartGrace),
		MagpieTimeout:      envBoundedDuration("MULTICA_WEB_MAGPIE_TIMEOUT", DefaultMagpieTimeout, MaxMagpieTimeout),
		Now:                now,
		StartedAt:          now(),
		Stdout:             os.Stdout,
		Stderr:             os.Stderr,
	}
}

func (c Config) withDefaults() Config {
	native := c.NativeMode
	home := c.Home
	if home == "" {
		if resolved, err := os.UserHomeDir(); err == nil {
			home = resolved
		}
	}
	nativeDataDir, nativeCertFile, nativeKeyFile, nativeDigestFile, nativeMasterKeyFile := nativeConfigPaths(home)
	if c.ListenAddr == "" {
		if native {
			c.ListenAddr = NativeDefaultListenAddr
		} else {
			c.ListenAddr = DefaultListenAddr
		}
	}
	c.Scheme = strings.ToLower(strings.TrimSpace(c.Scheme))
	if c.Scheme == "" {
		if native {
			c.Scheme = SchemeHTTP
		} else {
			c.Scheme = DefaultScheme
		}
	}
	if c.DataDir == "" {
		if native {
			c.DataDir = nativeDataDir
		} else {
			c.DataDir = DefaultDataDir
		}
	}
	if c.CertFile == "" {
		if native {
			c.CertFile = nativeCertFile
		} else {
			c.CertFile = DefaultCertFile
		}
	}
	if c.KeyFile == "" {
		if native {
			c.KeyFile = nativeKeyFile
		} else {
			c.KeyFile = DefaultKeyFile
		}
	}
	if c.AdminDigestFile == "" {
		if native {
			c.AdminDigestFile = nativeDigestFile
		} else {
			c.AdminDigestFile = DefaultDigestFile
		}
	}
	if c.MasterKeyFile == "" {
		if native {
			c.MasterKeyFile = nativeMasterKeyFile
		} else {
			c.MasterKeyFile = DefaultMasterKeyFile
		}
	}
	if c.StateFile == "" {
		c.StateFile = filepath.Join(c.DataDir, "state.json")
	}
	if c.Home == "" {
		c.Home = home
	}
	if c.Profile == "" {
		c.Profile = "main"
	}
	if c.DeviceName == "" {
		c.DeviceName = defaultDeviceNameFor(native)
	}
	if c.WorkspacesRoot == "" {
		if native {
			c.WorkspacesRoot = filepath.Join(c.Home, ".multica-runs")
		} else {
			c.WorkspacesRoot = filepath.Join(c.Home, "workspace", ".multica-runs")
		}
	}
	if c.ServerURL == "" {
		c.ServerURL = DefaultServerURL
	}
	if c.PATSecretFile == "" {
		c.PATSecretFile = RuntimePATSecretPath
	}
	if c.CodexWrapperPath == "" {
		c.CodexWrapperPath = defaultCodexWrapperPathFor(c.Home, native)
	}
	if c.DSHWrapperPath == "" {
		c.DSHWrapperPath = defaultDSHWrapperPathFor(c.Home, native)
	}
	if c.DaemonBackend == "" && native {
		c.DaemonBackend = DaemonBackendSystemd
	}
	if c.DaemonUnit == "" && native {
		c.DaemonUnit = defaultDaemonUnit(c.Profile)
	}
	if c.Systemctl == "" && c.daemonBackend() == DaemonBackendSystemd {
		c.Systemctl = DefaultSystemctl
	}
	if c.DaemonEnvFile == "" && c.daemonBackend() == DaemonBackendSystemd {
		c.DaemonEnvFile = filepath.Join(c.Home, ".config", "multica-web", "daemon.env")
	}
	if c.CLIInstallDir == "" {
		c.CLIInstallDir = filepath.Join(c.Home, ".local", "bin")
	}
	if c.CLIDownloadBaseURL == "" {
		c.CLIDownloadBaseURL = DefaultCLIDownloadBase
	}
	if c.HarnessDir == "" {
		if native {
			c.HarnessDir = filepath.Join(c.Home, ".local", "share", "multica-harness")
		} else {
			c.HarnessDir = DefaultHarnessDir
		}
	}
	if c.HarnessImageDir == "" {
		c.HarnessImageDir = DefaultHarnessImageDir
	}
	if c.HarnessRegistry == "" {
		value := ""
		if c.Env != nil {
			value = strings.TrimSpace(c.Env("NPM_CONFIG_REGISTRY"))
		}
		if value != "" {
			c.HarnessRegistry = value
		} else {
			c.HarnessRegistry = DefaultHarnessRegistry
		}
	}
	c.HarnessRegistry = strings.TrimRight(strings.TrimSpace(c.HarnessRegistry), "/")
	if c.HarnessStartupFile == "" {
		c.HarnessStartupFile = filepath.Join(c.DataDir, "harness-startup.json")
	}
	if c.ContainerInitFile == "" {
		c.ContainerInitFile = filepath.Join(c.Home, ".local", "state", "multica-runtime", "container-init.json")
	}
	if c.HarnessHTTPClient == nil {
		c.HarnessHTTPClient = &http.Client{Timeout: DefaultHarnessTimeout}
	}
	if c.StandaloneLibDir == "" {
		c.StandaloneLibDir = filepath.Join(c.Home, ".local", "lib", "multica-web")
	}
	if c.WebServiceUnit == "" {
		c.WebServiceUnit = DefaultWebServiceUnit
	}
	if c.ReleaseAPIURL == "" {
		c.ReleaseAPIURL = DefaultReleaseAPIURL
	}
	if c.ReleaseDownloadBaseURL == "" {
		c.ReleaseDownloadBaseURL = strings.TrimRight(DefaultReleaseDownloadBaseURL, "/")
	}
	if c.UpdateInterval <= 0 {
		c.UpdateInterval = DefaultUpdateInterval
	}
	if c.UpdateRetryDelay <= 0 {
		c.UpdateRetryDelay = DefaultUpdateRetryDelay
	}
	if c.UpdateMaxRetries <= 0 {
		c.UpdateMaxRetries = DefaultUpdateMaxRetries
	}
	if c.UpdateRequestTimeout <= 0 {
		c.UpdateRequestTimeout = DefaultUpdateRequestTimeout
	}
	if c.UpdateHTTPClient == nil {
		c.UpdateHTTPClient = &http.Client{Timeout: c.UpdateRequestTimeout}
	}
	if c.UpgradePlatformOS == "" {
		c.UpgradePlatformOS = runtime.GOOS
	}
	if c.UpgradePlatformArch == "" {
		c.UpgradePlatformArch = runtime.GOARCH
	}
	if c.Executable == nil {
		c.Executable = os.Executable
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
		// Probe with a minimal fixed environment so credentials, proxy settings
		// or other host variables never reach a CLI version check, while still
		// using the shared Harness PATH so managed CLIs and their node runtime
		// resolve exactly as they do for task processes.
		probePath := harnessPathForDefaults(c, nil)
		c.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			cmd.Env = []string{
				"PATH=" + probePath,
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
