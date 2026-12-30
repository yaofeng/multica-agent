package web

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yaofeng/multica-agent/internal/render"
)

func writeTestScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

const fakeSystemctlScript = `#!/bin/sh
state="${FAKE_SYSTEMCTL_STATE:?}"
log="$state/calls"
cmd=""
unit=""
for arg in "$@"; do
  case "$arg" in
    --user|--no-pager) ;;
    --property=*) ;;
    show|start|stop|restart|is-active|daemon-reload) cmd="$arg" ;;
    *) unit="$arg" ;;
  esac
done
case "$cmd" in
  show)
    if [ -f "$state/active" ]; then
      printf 'MainPID=%s\nActiveState=active\nSubState=running\n' "$(cat "$state/pid")"
    else
      printf 'MainPID=0\nActiveState=inactive\nSubState=dead\n'
    fi
    ;;
  start)
    printf 'start %s\n' "$unit" >> "$log"
    if [ -f "$state/external" ] || [ -f "$state/fail-start" ]; then
      echo "failed" >&2
      exit 1
    fi
    p="$(cat "$state/next_pid" 2>/dev/null || echo 111)"
    printf '%s\n' "$p" > "$state/pid"
    : > "$state/active"
    ;;
  stop)
    printf 'stop %s\n' "$unit" >> "$log"
    rm -f "$state/active"
    printf '0\n' > "$state/pid"
    ;;
  restart)
    printf 'restart %s\n' "$unit" >> "$log"
    ;;
  daemon-reload)
    printf 'daemon-reload\n' >> "$log"
    ;;
esac
`

const fakeMulticaStatusScript = `#!/bin/sh
if [ -f "${FAKE_DAEMON_EXTERNAL:-/nonexistent-external-marker}" ]; then
  printf '{"status":"running"}\n'
else
  printf '{"status":"stopped"}\n'
fi
`

func newSystemdRunnerConfig(t *testing.T, dir string) (Config, string, string) {
	t.Helper()
	home := filepath.Join(dir, "home")
	state := filepath.Join(dir, "systemd-state")
	bin := filepath.Join(dir, "bin")
	for _, path := range []string{home, state, bin} {
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	systemctl := filepath.Join(bin, "systemctl")
	multica := filepath.Join(bin, "multica")
	writeTestScript(t, systemctl, fakeSystemctlScript)
	writeTestScript(t, multica, fakeMulticaStatusScript)
	externalMarker := filepath.Join(state, "external-daemon")
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	cfg := Config{
		Home:            home,
		Profile:         "main",
		NativeMode:      true,
		DaemonBackend:   DaemonBackendSystemd,
		DaemonUnit:      "multica-daemon@main.service",
		Systemctl:       systemctl,
		DaemonEnvFile:   filepath.Join(home, ".config", "multica-web", "daemon.env"),
		MulticaCLI:      multica,
		WorkspacesRoot:  filepath.Join(home, ".multica-runs"),
		DeviceName:      "native-host",
		StatusTimeout:   2 * time.Second,
		CLIProbeTimeout: 2 * time.Second,
		Now:             func() time.Time { return now },
		Environ: func() []string {
			return append(os.Environ(),
				"FAKE_SYSTEMCTL_STATE="+state,
				"FAKE_DAEMON_EXTERNAL="+externalMarker,
				"MULTICA_TOKEN=plaintext-secret-token",
				"MULTICA_SERVER_URL=https://inherited.example.com",
			)
		},
		LookPath: func(name string) (string, error) { return filepath.Join(bin, name), nil },
	}
	return cfg, state, externalMarker
}

func readCalls(t *testing.T, state string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, "calls"))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDaemonRunnerSystemdBackendLifecycleAndShutdown(t *testing.T) {
	dir := t.TempDir()
	cfg, state, _ := newSystemdRunnerConfig(t, dir)
	if err := os.WriteFile(filepath.Join(state, "next_pid"), []byte("111\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewDaemonRunner(cfg)
	if runner.backendName() != DaemonBackendSystemd {
		t.Fatalf("backend = %q", runner.backendName())
	}
	if runner.Running() || runner.NeedsStop() {
		t.Fatal("inactive unit reported running")
	}
	target := CredentialTarget{Scheme: "https", Host: "central.example.com"}
	if err := runner.Start(ConnectionModeTakeover, target, "fp-1"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !runner.Running() || !runner.NeedsStop() {
		t.Fatal("started unit not reported running")
	}
	pid, ok := runner.PID()
	if !ok || pid != 111 {
		t.Fatalf("PID = %d,%v want 111,true", pid, ok)
	}
	instance, ok := runner.Identity()
	if !ok || instance == 0 {
		t.Fatalf("Identity = %d,%v", instance, ok)
	}
	envRaw, err := os.ReadFile(cfg.DaemonEnvFile)
	if err != nil {
		t.Fatalf("read daemon env file: %v", err)
	}
	envText := string(envRaw)
	if strings.Contains(envText, "MULTICA_TOKEN") || strings.Contains(envText, "plaintext-secret-token") {
		t.Fatalf("daemon env file leaked plaintext token: %s", envText)
	}
	if !strings.Contains(envText, "MULTICA_SERVER_URL=https://central.example.com") {
		t.Fatalf("daemon env file missing takeover target: %s", envText)
	}
	if !strings.Contains(envText, "MULTICA_DAEMON_DEVICE_NAME=native-host") {
		t.Fatalf("daemon env file missing device name: %s", envText)
	}
	harnessBin := filepath.Join(cfg.Home, ".local", "share", "multica-harness", "bin")
	if !strings.Contains(envText, "PATH="+harnessBin+string(os.PathListSeparator)) {
		t.Fatalf("daemon env file missing harness bin first in PATH: %s", envText)
	}
	if strings.Contains(envText, "MULTICA_CLAUDE_PATH=") {
		t.Fatalf("daemon env file set MULTICA_CLAUDE_PATH without managed claude: %s", envText)
	}
	info, err := os.Stat(cfg.DaemonEnvFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("daemon env file mode = %v want 0600", info.Mode().Perm())
	}
	if calls := readCalls(t, state); !strings.Contains(calls, "start multica-daemon@main.service") {
		t.Fatalf("systemctl calls = %q", calls)
	}

	// PID change while active advances the managed generation identity.
	if err := os.WriteFile(filepath.Join(state, "pid"), []byte("222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pid, ok = runner.PID()
	if !ok || pid != 222 {
		t.Fatalf("PID after change = %d,%v want 222,true", pid, ok)
	}
	nextInstance, _ := runner.Identity()
	if nextInstance <= instance {
		t.Fatalf("instance did not advance after MainPID change: %d -> %d", instance, nextInstance)
	}

	// Stopping/restarting the Web service must never stop the daemon unit.
	controller := &RuntimeController{cfg: cfg, daemon: runner, shutdownDone: make(chan struct{})}
	controller.shutdown(2 * time.Second)
	if _, err := os.Stat(filepath.Join(state, "active")); err != nil {
		t.Fatalf("Web shutdown stopped daemon unit: %v", err)
	}
	if calls := readCalls(t, state); strings.Contains(calls, "stop ") {
		t.Fatalf("Web shutdown invoked systemctl stop: %q", calls)
	}

	// A fresh Web process (restart) still sees the systemd unit as running.
	restarted := NewDaemonRunner(cfg)
	if !restarted.Running() {
		t.Fatal("unit not visible as running after Web restart")
	}
	if pid, ok := restarted.PID(); !ok || pid != 222 {
		t.Fatalf("restarted PID = %d,%v want 222,true", pid, ok)
	}
	if err := restarted.StopUntil(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatalf("StopUntil: %v", err)
	}
	if restarted.Running() || restarted.NeedsStop() {
		t.Fatal("stopped unit still reported running")
	}
	if calls := readCalls(t, state); strings.Count(calls, "stop ") != 1 {
		t.Fatalf("expected exactly one stop call, got %q", calls)
	}
}

func TestDaemonRunnerSystemdExternalDaemonNotStopped(t *testing.T) {
	dir := t.TempDir()
	cfg, state, externalMarker := newSystemdRunnerConfig(t, dir)
	if err := os.WriteFile(externalMarker, []byte("running\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := NewDaemonRunner(cfg)
	if !runner.Running() {
		t.Fatal("external daemon not reported as running")
	}
	if runner.NeedsStop() {
		t.Fatal("external daemon must not be marked as managed stop target")
	}
	if _, ok := runner.PID(); ok {
		t.Fatal("external daemon must not be reported as owned unit MainPID")
	}
	liveness := runner.LivenessView()
	if !liveness.Running || liveness.Owned || liveness.Label == "" || !strings.Contains(liveness.Detail, "外部") {
		t.Fatalf("external liveness = %+v", liveness)
	}
	if err := runner.StopUntil(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("StopUntil external: %v", err)
	}
	if err := runner.Stop(time.Second); err != nil {
		t.Fatalf("Stop external: %v", err)
	}
	if calls := readCalls(t, state); calls != "" {
		t.Fatalf("external daemon stop invoked systemctl: %q", calls)
	}
	err := runner.Start(ConnectionModeInherited, CredentialTarget{}, "fp")
	if err == nil || !strings.Contains(err.Error(), "外部") {
		t.Fatalf("Start with external daemon = %v, want external conflict", err)
	}
	if calls := readCalls(t, state); strings.Contains(calls, "start ") {
		t.Fatalf("external conflict still invoked systemctl start: %q", calls)
	}
}

func TestDaemonRunnerSystemdKeyBrokerUsesUnitMainPID(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "", false, nil)
	srv := setup.srv
	dir := t.TempDir()
	cfg, state, externalMarker := newSystemdRunnerConfig(t, dir)
	cfg.Home = srv.runtime.cfg.Home
	cfg.DaemonEnvFile = filepath.Join(dir, "daemon.env")
	runner := NewDaemonRunner(cfg)
	srv.runtime.daemon = runner
	srv.runtime.magpieKeyDaemonPID = nil
	pidPath := filepath.Join(state, "pid")
	if err := os.WriteFile(pidPath, []byte("4242\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "active"), []byte{}, 0o600); err != nil {
		t.Fatal(err)
	}
	brokerDir, err := os.MkdirTemp("/tmp", "mkb")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(brokerDir) })
	socket := filepath.Join(brokerDir, "k.sock")
	broker := newMagpieKeyBroker(srv.runtime, socket)
	peerParent := 4242
	broker.peerIdentity = func(net.Conn) (magpieKeyPeer, bool) {
		return magpieKeyPeer{PID: 12345, UID: uint32(os.Getuid())}, true
	}
	broker.processParent = func(pid int) (int, bool) {
		if pid == 12345 {
			return peerParent, true
		}
		return 0, false
	}
	if err := broker.start(); err != nil {
		t.Fatalf("broker.start: %v", err)
	}
	t.Cleanup(broker.close)
	response, err := requestMagpieKey(socket, "dsh")
	if err != nil || !response.Allowed || response.APIKey != syncTestKey {
		t.Fatalf("descendant of unit MainPID denied: response=%+v err=%v", response, err)
	}
	// A restarted daemon unit has a new MainPID; the old PID tree is no longer
	// the owned daemon and must be rejected until it is a descendant of the new
	// MainPID.
	if err := os.WriteFile(pidPath, []byte("5353\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := requestMagpieKey(socket, "dsh"); err == nil {
		t.Fatal("caller under old MainPID unexpectedly allowed after unit restart")
	}
	peerParent = 5353
	response, err = requestMagpieKey(socket, "dsh")
	if err != nil || !response.Allowed || response.APIKey != syncTestKey {
		t.Fatalf("descendant of new unit MainPID denied: response=%+v err=%v", response, err)
	}
	// An external daemon (unit inactive, daemon status running) has no unit
	// MainPID and therefore cannot authenticate through the Key Broker.
	if err := os.Remove(filepath.Join(state, "active")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(externalMarker, []byte("running\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if pid, ok := runner.PID(); ok {
		t.Fatalf("external daemon returned unit MainPID %d", pid)
	}
	if _, err := requestMagpieKey(socket, "dsh"); err == nil {
		t.Fatal("external daemon caller unexpectedly allowed by Key Broker")
	}
}

func TestNativeConfigDefaultsAndContainerCompatibility(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{
		"MULTICA_NATIVE_MODE", "MULTICA_DEPLOY_MODE", "MULTICA_WEB_LISTEN", "MULTICA_WEB_SCHEME",
		"MULTICA_PROFILE", "MULTICA_WEB_DATA_DIR", "MULTICA_WEB_CERT_FILE", "MULTICA_WEB_KEY_FILE",
		"MULTICA_WEB_ADMIN_DIGEST_FILE", "MULTICA_WEB_MASTER_KEY_FILE", "MULTICA_WEB_STATE_FILE",
		"MULTICA_DAEMON_BACKEND", "MULTICA_DAEMON_UNIT", "MULTICA_SYSTEMCTL", "MULTICA_DAEMON_ENV_FILE",
		"MULTICA_CLI_INSTALL_DIR", "MULTICA_CLI_OFFLINE_DIR", "MULTICA_CLI_DOWNLOAD_BASE_URL",
		"MULTICA_WORKSPACES_ROOT", "MULTICA_DAEMON_DEVICE_NAME", "MULTICA_CODEX_WRAPPER_PATH",
		"MULTICA_DSH_WRAPPER_PATH", "MULTICA_CLI_PATH",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("HOME", home)

	container := LoadConfig()
	if container.NativeMode {
		t.Fatal("container mode unexpectedly native")
	}
	if container.DaemonBackend != DaemonBackendChild || container.ListenAddr != DefaultListenAddr || container.Scheme != SchemeHTTPS {
		t.Fatalf("container defaults changed: backend=%q listen=%q scheme=%q", container.DaemonBackend, container.ListenAddr, container.Scheme)
	}
	if container.DataDir != DefaultDataDir || container.CertFile != DefaultCertFile || container.AdminDigestFile != DefaultDigestFile {
		t.Fatalf("container paths changed: data=%q cert=%q digest=%q", container.DataDir, container.CertFile, container.AdminDigestFile)
	}
	if container.DeviceName != "multica-docker" || container.WorkspacesRoot != "/workspace/.multica-runs" {
		t.Fatalf("container daemon defaults changed: device=%q workspaces=%q", container.DeviceName, container.WorkspacesRoot)
	}
	if container.CodexWrapperPath != DefaultCodexWrapperPath || container.DSHWrapperPath != DefaultDSHWrapperPath {
		t.Fatalf("container wrapper defaults changed: codex=%q dsh=%q", container.CodexWrapperPath, container.DSHWrapperPath)
	}

	t.Setenv("MULTICA_NATIVE_MODE", "1")
	native := LoadConfig()
	if !native.NativeMode || native.DaemonBackend != DaemonBackendSystemd {
		t.Fatalf("native mode not enabled: native=%v backend=%q", native.NativeMode, native.DaemonBackend)
	}
	if native.ListenAddr != NativeDefaultListenAddr || native.Scheme != SchemeHTTP {
		t.Fatalf("native listen/scheme = %q/%q", native.ListenAddr, native.Scheme)
	}
	if native.DataDir != filepath.Join(home, ".local", "share", "multica-web") {
		t.Fatalf("native data dir = %q", native.DataDir)
	}
	if native.CertFile != filepath.Join(home, ".config", "multica-web", "tls", "admin.crt") ||
		native.KeyFile != filepath.Join(home, ".config", "multica-web", "tls", "admin.key") {
		t.Fatalf("native tls paths = %q / %q", native.CertFile, native.KeyFile)
	}
	if native.AdminDigestFile != filepath.Join(home, ".config", "multica-web", "secrets", "web_admin_digest") ||
		native.MasterKeyFile != filepath.Join(home, ".config", "multica-web", "secrets", "web_master") {
		t.Fatalf("native secret paths = %q / %q", native.AdminDigestFile, native.MasterKeyFile)
	}
	if native.WorkspacesRoot != filepath.Join(home, ".multica-runs") {
		t.Fatalf("native workspaces root = %q", native.WorkspacesRoot)
	}
	if native.DeviceName == "multica-docker" || native.DeviceName == "" {
		t.Fatalf("native device name = %q", native.DeviceName)
	}
	if native.DaemonUnit != "multica-daemon@main.service" || native.DaemonEnvFile == "" {
		t.Fatalf("native unit/env = %q / %q", native.DaemonUnit, native.DaemonEnvFile)
	}
	if native.CodexWrapperPath != filepath.Join(home, ".local", "bin", "multica-codex-wrapper") ||
		native.DSHWrapperPath != filepath.Join(home, ".local", "bin", "multica-dsh-wrapper") {
		t.Fatalf("native wrapper paths = %q / %q", native.CodexWrapperPath, native.DSHWrapperPath)
	}
	if native.CLIInstallDir != filepath.Join(home, ".local", "bin") {
		t.Fatalf("native cli install dir = %q", native.CLIInstallDir)
	}

	// MULTICA_DEPLOY_MODE=native is equivalent, and an explicit child backend
	// still overrides the native default.
	t.Setenv("MULTICA_NATIVE_MODE", "")
	t.Setenv("MULTICA_DEPLOY_MODE", "native")
	if cfg := LoadConfig(); !cfg.NativeMode || cfg.DaemonBackend != DaemonBackendSystemd {
		t.Fatalf("MULTICA_DEPLOY_MODE=native not honored: native=%v backend=%q", cfg.NativeMode, cfg.DaemonBackend)
	}
	t.Setenv("MULTICA_DAEMON_BACKEND", DaemonBackendChild)
	if cfg := LoadConfig(); cfg.DaemonBackend != DaemonBackendChild {
		t.Fatalf("explicit child backend override lost: %q", cfg.DaemonBackend)
	}
}

func TestEnsurePrivateDirPreservesExistingPermissions(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "host-harness")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(existing, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensurePrivateDir(existing); err != nil {
		t.Fatalf("ensurePrivateDir existing: %v", err)
	}
	info, err := os.Stat(existing)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("existing directory permissions changed to %v, want 0755", info.Mode().Perm())
	}
	fresh := filepath.Join(dir, "new-dir")
	if err := ensurePrivateDir(fresh); err != nil {
		t.Fatalf("ensurePrivateDir new: %v", err)
	}
	info, err = os.Stat(fresh)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("new directory permissions = %v, want 0700", info.Mode().Perm())
	}
	strict := filepath.Join(dir, "web-owned")
	if err := os.MkdirAll(strict, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureStrictPrivateDir(strict); err != nil {
		t.Fatalf("ensureStrictPrivateDir: %v", err)
	}
	info, err = os.Stat(strict)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("strict directory permissions = %v, want 0700", info.Mode().Perm())
	}
	target := filepath.Join(dir, "real")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if err := ensurePrivateDir(link); err == nil {
		t.Fatal("ensurePrivateDir accepted symlink directory")
	}
}

func TestNativeOverviewAndSyncCopyDropContainerOnlyWording(t *testing.T) {
	plan := &render.SyncPlan{Targets: []render.TargetPlan{{
		Tool:          "codex",
		Blocked:       true,
		BlockedClass:  string(render.RefusalPath),
		BlockedPath:   "/home/user/.codex/config.toml",
		BlockedReason: "skipping Codex configuration /home/user/.codex/config.toml: is a symlink",
		Refusals: []render.Refusal{{
			Class:  render.RefusalPath,
			Path:   "/home/user/.codex/config.toml",
			Reason: "skipping Codex configuration /home/user/.codex/config.toml: is a symlink",
		}},
	}}}
	view := syncPreviewView(syncSelection{Targets: []string{"codex"}}, plan, SyncSourceView{})
	found := false
	for _, warning := range view.Warnings {
		if strings.Contains(warning, symlinkRefusalPhrase) {
			found = true
		}
	}
	if !found {
		t.Fatalf("preview warnings missing symlink phrase: %v", view.Warnings)
	}
	item := SyncItemResult{
		Tool: "codex", Result: SyncResultBlocked, Class: string(render.RefusalPath),
		Reason: "skipping Codex configuration /home/user/.codex/config.toml: is a symlink",
	}
	fillSyncItemPresentation(&item)
	if !strings.Contains(item.Description, symlinkRefusalPhrase) {
		t.Fatalf("blocked sync description missing symlink phrase: %q", item.Description)
	}
	if strings.Contains(item.Description, "容器") {
		t.Fatalf("native blocked description contains container wording: %q", item.Description)
	}
	if got := webManagedSourceLabel(true); got != "Web 管理" {
		t.Fatalf("native source label = %q", got)
	}
	if got := webManagedSourceLabel(false); got != "Web 管理 · 重建后保留" {
		t.Fatalf("container source label = %q", got)
	}
}

func writeFakeCLI(t *testing.T, path, version string) {
	t.Helper()
	writeTestScript(t, path, "#!/bin/sh\necho \"multica "+version+"\"\n")
}

func sha256HexBytes(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func makeCLITarGz(t *testing.T, script string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	header := &tar.Header{Name: "multica", Mode: 0o755, Size: int64(len(script)), Typeflag: tar.TypeReg}
	if err := tw.WriteHeader(header); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write([]byte(script)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestInstallMulticaCLIOfflineBackupAndStamp(t *testing.T) {
	dir := t.TempDir()
	installDir := filepath.Join(dir, "bin")
	offlineDir := filepath.Join(dir, "offline")
	for _, path := range []string{installDir, offlineDir} {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFakeCLI(t, filepath.Join(offlineDir, "multica"), "0.17.1")
	binaryRaw, err := os.ReadFile(filepath.Join(offlineDir, "multica"))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256HexBytes(binaryRaw)
	if err := os.WriteFile(filepath.Join(offlineDir, "SHA256SUMS"), []byte(digest+"  multica\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldPath := filepath.Join(installDir, "multica")
	if err := os.WriteFile(oldPath, []byte("#!/bin/sh\necho old\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Home: dir, NativeMode: true, Now: func() time.Time { return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC) }}
	cfg.LookPath = func(name string) (string, error) { return filepath.Join(installDir, name), nil }
	result, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
		Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
	})
	if err != nil {
		t.Fatalf("offline install: %v", err)
	}
	if result.Source != "offline" || result.Path != oldPath || result.SHA256 != digest {
		t.Fatalf("offline result = %+v", result)
	}
	installed, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(installed) != string(binaryRaw) {
		t.Fatalf("installed binary mismatch")
	}
	info, err := os.Stat(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("installed mode = %v", info.Mode().Perm())
	}
	stamp, err := os.ReadFile(filepath.Join(installDir, CLIVersionStampFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(stamp) != "0.17.1\n"+digest+"\n" {
		t.Fatalf("stamp = %q", string(stamp))
	}
	if result.Backup == "" {
		t.Fatal("non-managed existing binary was not backed up")
	}
	backupRaw, err := os.ReadFile(result.Backup)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(backupRaw), "echo old") {
		t.Fatalf("backup content = %q", string(backupRaw))
	}
	// Re-installing over a managed binary still backs up the previous file.
	second, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
		Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
	})
	if err != nil {
		t.Fatalf("second offline install: %v", err)
	}
	if second.Backup == "" || second.Backup == result.Backup {
		t.Fatalf("second install backup = %q (first %q)", second.Backup, result.Backup)
	}
	backups, err := filepath.Glob(filepath.Join(installDir, "multica.bak.*"))
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 2 {
		t.Fatalf("backups = %v, want 2", backups)
	}
	// Checksum mismatch rejects offline install and leaves the binary intact.
	if err := os.WriteFile(filepath.Join(offlineDir, "SHA256SUMS"), []byte(strings.Repeat("0", 64)+"  multica\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
		Version: "0.17.1", InstallDir: installDir, OfflineDir: offlineDir,
	}); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("bad checksum error = %v", err)
	}
	afterBad, err := os.ReadFile(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterBad) != string(binaryRaw) {
		t.Fatal("bad checksum modified installed binary")
	}
	// Command entrypoint succeeds for a valid offline cache.
	if err := os.WriteFile(filepath.Join(offlineDir, "SHA256SUMS"), []byte(digest+"  multica\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := RunInstallCLI(cfg, []string{"--version", "0.17.1", "--install-dir", installDir, "--offline-dir", offlineDir}); code != 0 {
		t.Fatalf("RunInstallCLI exit code = %d", code)
	}
}

func TestInstallMulticaCLIOnlineMockAndWhitelistGate(t *testing.T) {
	archive := makeCLITarGz(t, "#!/bin/sh\necho \"multica 0.17.1\"\n")
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Path != "/v0.17.1/multica-cli-0.17.1-linux-amd64.tar.gz" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	dir := t.TempDir()
	installDir := filepath.Join(dir, "bin")
	cfg := Config{Home: dir, NativeMode: true, CLIDownloadBaseURL: server.URL, Now: func() time.Time { return time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC) }}
	cfg.LookPath = func(name string) (string, error) { return filepath.Join(installDir, name), nil }
	result, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
		Version: "0.17.1", InstallDir: installDir, DownloadBaseURL: server.URL,
	})
	if err != nil {
		t.Fatalf("online install: %v", err)
	}
	if result.Source != "online" || !result.Executed || requests != 1 {
		t.Fatalf("online result = %+v requests=%d", result, requests)
	}
	raw, err := os.ReadFile(result.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "multica 0.17.1") {
		t.Fatalf("online installed binary = %q", string(raw))
	}
	// Whitelist gate rejects an unverified version before any network access.
	before := requests
	if _, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
		Version: "0.18.0", InstallDir: installDir, DownloadBaseURL: server.URL,
	}); err == nil || !strings.Contains(err.Error(), "白名单") {
		t.Fatalf("whitelist error = %v", err)
	}
	if requests != before {
		t.Fatalf("whitelist rejection still contacted download server: %d -> %d", before, requests)
	}
	if code := RunInstallCLI(cfg, []string{"--version", "0.18.0", "--install-dir", installDir, "--download-base-url", server.URL}); code == 0 {
		t.Fatal("RunInstallCLI accepted unverified version")
	}
	if requests != before {
		t.Fatalf("RunInstallCLI whitelist rejection contacted server")
	}
	// A downloaded binary that reports a different version is rejected and the
	// existing installed binary remains intact.
	mismatchServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(makeCLITarGz(t, "#!/bin/sh\necho \"multica 0.18.0\"\n"))
	}))
	defer mismatchServer.Close()
	if _, err := InstallMulticaCLI(t.Context(), cfg, InstallCLIOptions{
		Version: "0.17.1", InstallDir: installDir, DownloadBaseURL: mismatchServer.URL,
	}); err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Fatalf("version mismatch error = %v", err)
	}
	after, err := os.ReadFile(filepath.Join(installDir, "multica"))
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(raw) {
		t.Fatal("version mismatch overwrote installed binary")
	}
}

func TestNativeWebCLIInstallEndpoint(t *testing.T) {
	dir := t.TempDir()
	offlineDir := filepath.Join(dir, "offline")
	if err := os.MkdirAll(offlineDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFakeCLI(t, filepath.Join(offlineDir, "multica"), "0.17.1")
	raw, err := os.ReadFile(filepath.Join(offlineDir, "multica"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(offlineDir, "SHA256SUMS"), []byte(sha256HexBytes(raw)+"  multica\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := newTestEnv(t)
	env.cfg.NativeMode = true
	env.cfg.Scheme = SchemeHTTPS
	env.cfg.CLIOfflineDir = offlineDir
	env.cfg.CLIInstallDir = filepath.Join(dir, "bin")
	target := filepath.Join(dir, "bin", "multica")
	env.cfg.LookPath = func(name string) (string, error) {
		if name == "multica" {
			if _, err := os.Stat(target); err == nil {
				return target, nil
			}
		}
		return "", errors.New("not found")
	}
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer srv.Close()
	session, csrf := newBAPISession(t, srv)
	code, view := apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/cli/versions", nil)
	if code != http.StatusOK || view["action"] != CLIActionInstall || view["recommended"] != "0.17.1" || view["allowed"] != true {
		t.Fatalf("versions code=%d view=%v", code, view)
	}
	code, prepared := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/prepare", map[string]any{
		"action": "install", "version": "0.17.1",
	})
	if code != http.StatusOK {
		t.Fatalf("prepare code=%d payload=%v", code, prepared)
	}
	token, _ := prepared["confirm_token"].(string)
	if token == "" {
		t.Fatalf("prepare missing token: %v", prepared)
	}
	code, started := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{"confirm_token": token})
	if code != http.StatusAccepted {
		t.Fatalf("install code=%d payload=%v", code, started)
	}
	opID, _ := started["operation_id"].(string)
	if opID == "" {
		t.Fatalf("install missing operation id: %v", started)
	}
	var op map[string]any
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		code, op = apiJSONCall(t, srv, session, csrf, http.MethodGet, "/api/multica/operations/"+opID, nil)
		if code != http.StatusOK {
			t.Fatalf("operation code=%d payload=%v", code, op)
		}
		if op["status"] != "running" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if op["status"] != "success" {
		t.Fatalf("operation status=%v payload=%v", op["status"], op)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("installed multica missing: %v", err)
	}
	// A consumed token cannot be replayed.
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{"confirm_token": token})
	if code == http.StatusAccepted || code == http.StatusOK {
		t.Fatalf("replayed confirm token accepted: code=%d", code)
	}
	// Missing token is rejected before any operation starts.
	code, _ = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/cli/install", map[string]any{})
	if code != http.StatusBadRequest {
		t.Fatalf("empty token code=%d, want 400", code)
	}

	containerEnv := newTestEnv(t)
	containerEnv.cfg.CLIInstallDir = filepath.Join(dir, "container-bin")
	containerSrv, err := New(containerEnv.cfg)
	if err != nil {
		t.Fatalf("New container: %v", err)
	}
	defer containerSrv.Close()
	cSession, cCSRF := newBAPISession(t, containerSrv)
	code, _ = apiJSONCall(t, containerSrv, cSession, cCSRF, http.MethodPost, "/api/multica/cli/install", map[string]any{})
	if code != http.StatusForbidden {
		t.Fatalf("container install endpoint code=%d, want 403", code)
	}
	if _, err := os.Stat(filepath.Join(dir, "container-bin", "multica")); err == nil {
		t.Fatal("container mode install endpoint wrote a binary")
	}
}
