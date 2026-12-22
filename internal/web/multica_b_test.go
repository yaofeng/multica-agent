package web

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// startBEnv builds a server from a test environment after optional config
// mutation, and closes it when the test completes.
func startBEnv(t *testing.T, mutate func(*testEnv)) (*Server, *testEnv) {
	t.Helper()
	env := newTestEnv(t)
	env.cfg.MulticaCLI = filepath.Join(env.dir, "fake-multica")
	env.cfg.RunCommand = func(_ context.Context, name string, args ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.ResolveHostIP = func(host string) ([]string, error) {
		return []string{"93.184.216.34"}, nil
	}
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	writeFakeMultica(t, env.cfg.MulticaCLI, "ok")
	if mutate != nil {
		mutate(env)
	}
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv, env
}

func writeFakeMultica(t *testing.T, path, body string) {
	t.Helper()
	script := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func saveTestConnection(t *testing.T, srv *Server, target, pat string) {
	t.Helper()
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: target, PAT: pat}); err != nil {
		t.Fatalf("saveConnection: %v", err)
	}
}

func newBAPISession(t *testing.T, srv *Server) (*http.Cookie, string) {
	t.Helper()
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	return session, csrf
}

func apiJSONCall(t *testing.T, srv *Server, session *http.Cookie, csrf, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, "https://127.0.0.1:18443"+path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Origin", "https://127.0.0.1:18443")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if session != nil {
		req.AddCookie(session)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	out := map[string]any{}
	if rec.Body.Len() > 0 {
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
	}
	return rec.Code, out
}

func TestRuntimeGateReadsModesInsideLockAfterAcquire(t *testing.T) {
	home := t.TempDir()
	paths := RuntimeContractForHome(home)
	if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeInherited); err != nil {
		t.Fatal(err)
	}
	// The old entry starts in inherited mode, then a Web-style owner takes the
	// lock and switches Multica to takeover before the gate acquires it. The
	// gate must read the marker only after acquiring the lock and block.
	holder, err := AcquireRuntimeLock(home)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeTakeover); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(home, "ran")
	var stderr bytes.Buffer
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMultica, Profile: "main",
		Argv: []string{"/bin/sh", "-c", "touch " + ran}, Stderr: &stderr,
	})
	if code == 0 {
		t.Fatalf("gate allowed after takeover marker written while locked; stderr=%s", stderr.String())
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("blocked command ran")
	}
	holder.Release()
}

func TestRuntimeGateHoldsLockAndDoesNotRenderWhenBusy(t *testing.T) {
	home := t.TempDir()
	renderLog := filepath.Join(home, "render.log")
	render := filepath.Join(home, "render.sh")
	if err := os.WriteFile(render, []byte("#!/bin/sh\necho rendered >> "+renderLog+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	holder, err := AcquireRuntimeLock(home)
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMagpie, Profile: "main", RenderOnly: true,
		RenderCommand: render, Stdout: &stdout, Stderr: &stderr,
	})
	if code != 0 {
		t.Fatalf("render-only code = %d", code)
	}
	if _, err := os.Stat(renderLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rendered while another process held the runtime lock")
	}
	if !strings.Contains(stderr.String(), "跳过 Magpie 渲染") {
		t.Fatalf("missing lock-busy warning: %s", stderr.String())
	}
	holder.Release()
}

func TestRuntimeGateRendersInheritedMagpieBeforeBlockingTakeoverMultica(t *testing.T) {
	home := t.TempDir()
	paths := RuntimeContractForHome(home)
	marker, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeTakeover)
	if err != nil {
		t.Fatal(err)
	}
	if marker.Services.Magpie.Mode != RuntimeModeInherited {
		t.Fatalf("magpie mode = %q", marker.Services.Magpie.Mode)
	}
	renderLog := filepath.Join(home, "render.log")
	render := filepath.Join(home, "render.sh")
	if err := os.WriteFile(render, []byte("#!/bin/sh\necho rendered >> "+renderLog+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMultica, Profile: "main", RenderCommand: render,
		Argv: []string{"/bin/sh", "-c", "exit 0"}, Stdout: &stdout, Stderr: &stderr,
	})
	if code == 0 {
		t.Fatal("Multica takeover gate allowed login")
	}
	raw, err := os.ReadFile(renderLog)
	if err != nil || strings.TrimSpace(string(raw)) != "rendered" {
		t.Fatalf("Magpie was not rendered before Multica block: %v %q", err, raw)
	}
	if !strings.Contains(stdout.String(), "Rendering Magpie") {
		t.Fatalf("missing render message: %s", stdout.String())
	}
	if !strings.Contains(stderr.String(), "已由 Web 接管") {
		t.Fatalf("missing Multica blocked message: %s", stderr.String())
	}
}

func TestRuntimeGateDoesNotRenderMagpieWhenMagpieTakeover(t *testing.T) {
	home := t.TempDir()
	paths := RuntimeContractForHome(home)
	if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMagpie, RuntimeModeTakeover); err != nil {
		t.Fatal(err)
	}
	renderLog := filepath.Join(home, "render.log")
	render := filepath.Join(home, "render.sh")
	if err := os.WriteFile(render, []byte("#!/bin/sh\necho rendered >> "+renderLog+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMagpie, Profile: "main", RenderOnly: true,
		RenderCommand: render, Stdout: &stdout, Stderr: &stderr,
	})
	if code != 0 {
		t.Fatalf("render-only code = %d", code)
	}
	if _, err := os.Stat(renderLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("rendered Magpie while Magpie was in takeover mode")
	}
}

func TestWebRuntimeLockBusyIsReadOnlyForAllWrites(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.MulticaCLI = filepath.Join(env.dir, "fake-multica")
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	writeFakeMultica(t, env.cfg.MulticaCLI, "ok")
	holder, err := AcquireRuntimeLock(env.cfg.Home)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatalf("New with busy lock: %v", err)
	}
	defer srv.Close()
	session, _ := loginSession(t, srv)
	csrf := overviewCSRF(t, srv, session)
	view := srv.runtime.pageView()
	if !view.Status.LockHeld || view.Status.LockMessage == "" {
		t.Fatalf("page does not report lock held: %+v", view.Status)
	}
	calls := []struct {
		path string
		body any
	}{
		{"/api/multica/connection/save", map[string]any{"target": "https://example.test", "pat": "pat-x"}},
		{"/api/multica/connection/clear", map[string]any{"confirm_token": "x"}},
		{"/api/multica/connection/restore", map[string]any{"confirm_token": "x"}},
		{"/api/multica/login", map[string]any{"confirm_token": "x"}},
		{"/api/multica/workspaces/query", map[string]any{}},
		{"/api/multica/workspaces/change", map[string]any{"workspace": "ws"}},
		{"/api/multica/daemon/start", map[string]any{}},
		{"/api/multica/daemon/stop", map[string]any{"confirm_token": "x"}},
		{"/api/multica/daemon/restart", map[string]any{"confirm_token": "x"}},
	}
	for _, call := range calls {
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, call.path, call.body)
		if code != http.StatusConflict {
			t.Errorf("%s status = %d body=%v, want 409", call.path, code, payload)
			continue
		}
		if msg, _ := payload["error"].(string); !strings.Contains(msg, "运行锁") {
			t.Errorf("%s error = %q, want lock reason", call.path, msg)
		}
	}
}

func TestWebCoreStartsWithMissingAdminMaterialAndOwnsDaemon(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.MulticaCLI = filepath.Join(env.dir, "fake-multica")
	env.cfg.RunCommand = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	writeFakeMultica(t, env.cfg.MulticaCLI, `
if [ "$1" = "--version" ]; then echo "multica 0.17.1"; exit 0; fi
if [ "$2" = "daemon" ] && [ "$3" = "status" ]; then echo '{"status":"stopped"}'; exit 0; fi
`)
	if err := os.Remove(env.cfg.CertFile); err != nil {
		t.Fatal(err)
	}
	if _, err := New(env.cfg); err == nil {
		t.Fatal("New succeeded without admin certificate")
	}
	if _, err := os.Stat(RuntimeContractForHome(env.cfg.Home).Lock); err == nil {
		t.Fatal("failed New left runtime.lock behind")
	}
	// serveWithContext must still start the supervision core. Opening the lock
	// and core directly mirrors that path after admin material validation.
	lock, err := AcquireRuntimeLock(env.cfg.Home)
	if err != nil {
		t.Fatal(err)
	}
	store := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.cfg.Now)
	if err := store.Start(); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	rt := newRuntimeController(cfg, store, lock, nil)
	rt.initializeRuntime(nil)
	defer rt.close()
	if rt.lockErr != nil || rt.stateErr != nil || rt.recoveryErr() != nil {
		t.Fatalf("runtime core failed: lock=%v state=%v recovery=%v", rt.lockErr, rt.stateErr, rt.recoveryErr())
	}
}

func TestPendingForwardRecoveryWritesMarkerAndState(t *testing.T) {
	srv, env := startBEnv(t, nil)
	target, err := ParseCredentialTarget("https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.store.PutCredential(ServiceMultica, "pat", target, 1, []byte("pat-pending")); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	record := &ConnectionRecord{Target: target, Profile: "main", CredentialField: "pat", CredentialVersion: 1}
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
		Mode:     ConnectionModeTakeover,
		Snapshot: ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: record},
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	srv.Close()

	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.runtime.recoveryErr() != nil {
		t.Fatalf("recovery failed: %v", restarted.runtime.recoveryErr())
	}
	if _, exists, err := LoadRuntimeModePending(paths.Pending); err != nil || exists {
		t.Fatalf("pending not removed: exists=%v err=%v", exists, err)
	}
	marker, exists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil || !exists {
		t.Fatalf("marker missing: %v", err)
	}
	mode, err := RuntimeServiceMode(marker, exists, ServiceMultica)
	if err != nil || mode != RuntimeModeTakeover {
		t.Fatalf("marker mode = %q err=%v", mode, err)
	}
	after, _ := restarted.runtime.store.Snapshot()
	if after.Revision < pending.TargetRevision || after.Connections.Multica.Mode != ConnectionModeTakeover ||
		after.Connections.Multica.Saved == nil || after.Connections.Multica.Saved.Target != target {
		t.Fatalf("state not forward-filled: %+v", after.Connections.Multica)
	}
	view := restarted.runtime.pageView()
	if view.Status.State != MulticaStateNeedLogin {
		t.Fatalf("takeover without effective login state = %q", view.Status.State)
	}
}

func TestPendingCommittedRecoveryAndMismatchManualRecovery(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-committed")
	snapshot, _ := srv.runtime.store.Snapshot()
	saved := snapshot.Connections.Multica.Saved
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: snapshot.Revision - 1, TargetRevision: snapshot.Revision,
		Mode:     ConnectionModeTakeover,
		Snapshot: ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: copyConnectionRecord(saved)},
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	if restarted.runtime.recoveryErr() != nil {
		restarted.Close()
		t.Fatalf("committed pending recovery: %v", restarted.runtime.recoveryErr())
	}
	if _, exists, _ := LoadRuntimeModePending(paths.Pending); exists {
		restarted.Close()
		t.Fatal("pending not removed after committed recovery")
	}
	restarted.Close()

	// Marker not at target for already committed state => manual recovery.
	marker, exists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil || !exists {
		t.Fatal(err)
	}
	if _, err := WriteTakeoverMarkerForService(paths.Marker, marker, exists, "main", ServiceMultica, RuntimeModeInherited); err != nil {
		t.Fatal(err)
	}
	current, _ := restarted.runtime.store.Snapshot()
	pending.BaselineRevision = current.Revision - 1
	pending.TargetRevision = current.Revision
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	broken, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer broken.Close()
	if broken.runtime.recoveryErr() == nil {
		t.Fatal("marker/state mismatch did not enter manual recovery")
	}
	if view := broken.runtime.pageView(); view.Status.State != MulticaStateRecovery {
		t.Fatalf("mismatch state = %q, want manual_recovery", view.Status.State)
	}
}

func TestClearPendingCrashForwardAndCleanupRetry(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-clear")
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	profileRaw := []byte(`{"token":"pat-clear","server_url":"https://example.test","theme":"dark"}`)
	if err := os.WriteFile(profilePath, profileRaw, 0o640); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	digest := profileCleanupDigest("pat-clear", snapshot.Connections.Multica.Saved.Target)
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
		Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
		DeleteCredentials: true,
		Cleanup:           &RuntimePendingCleanup{Profile: profile, TokenDigest: digest},
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeDisabled); err != nil {
		t.Fatal(err)
	}
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.runtime.recoveryErr() != nil {
		t.Fatalf("clear recovery: %v", restarted.runtime.recoveryErr())
	}
	after, _ := restarted.runtime.store.Snapshot()
	if after.Connections.Multica.Mode != ConnectionModeDisabled || len(after.Credentials) != 0 {
		t.Fatalf("clear state not applied: mode=%s creds=%d", after.Connections.Multica.Mode, len(after.Credentials))
	}
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "pat-clear") || strings.Contains(string(raw), "server_url") || !strings.Contains(string(raw), "theme") {
		t.Fatalf("profile cleanup result = %s", raw)
	}
	info, _ := os.Stat(profilePath)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("profile mode changed to %o", info.Mode().Perm())
	}
	if _, exists, _ := LoadRuntimeProfileCleanup(paths.Cleanup); exists {
		t.Fatal("cleanup record remained after successful cleanup")
	}
}

func TestProfileCleanupRetryStaysWhenProfileChanged(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-cleanup")
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	// A different login was written after the clear committed: cleanup must not
	// remove it and must remain retryable.
	if err := os.WriteFile(profilePath, []byte(`{"token":"different-pat","server_url":"https://example.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	digest := profileCleanupDigest("pat-cleanup", snapshot.Connections.Multica.Saved.Target)
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := WriteRuntimeProfileCleanup(paths.Cleanup, RuntimeProfileCleanup{
		Version: 1, Service: ServiceMultica, Profile: profile, TokenDigest: digest,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeDisabled); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.store.Update(func(state *State) error {
		state.Connections.Multica = ServiceConnectionState{Mode: ConnectionModeDisabled}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.retryProfileCleanup(); err == nil {
		t.Fatal("cleanup removed a profile whose login changed")
	}
	if _, exists, _ := LoadRuntimeProfileCleanup(paths.Cleanup); !exists {
		t.Fatal("cleanup record disappeared on mismatch")
	}
	view := srv.runtime.pageView()
	if view.ProfileCleanup == nil || !view.ProfileCleanup.Pending || !view.ProfileCleanup.Retryable {
		t.Fatalf("page cleanup view = %+v", view.ProfileCleanup)
	}
	raw, _ := os.ReadFile(profilePath)
	if !strings.Contains(string(raw), "different-pat") {
		t.Fatal("changed profile login was modified")
	}
}

func TestPendingStrictValidationRejectsUnknownFieldsAndBadRevisions(t *testing.T) {
	valid := `{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"}}`
	if _, err := ParseRuntimeModePending([]byte(valid)); err != nil {
		t.Fatalf("valid v2 pending rejected: %v", err)
	}
	for _, raw := range []string{
		`{"version":1,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"}}`,
		`{"version":2,"service":"multica","baseline_revision":2,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"}}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"},"extra":1}`,
		`{"version":2,"service":"sync","baseline_revision":1,"target_revision":2,"mode":"disabled","snapshot":{"mode":"disabled"}}`,
	} {
		if _, err := ParseRuntimeModePending([]byte(raw)); err == nil {
			t.Errorf("pending accepted invalid shape: %s", raw)
		}
	}
}

func TestLoginProxyRejectsOtherTargetsPlainHTTPAndBadResolution(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg.withDefaults()
	cfg.ResolveHostIP = func(host string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	target, err := ParseCredentialTarget("https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := startLoginEgressProxy(cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	proxyAddr := strings.TrimPrefix(proxy.URL(), "http://")

	send := func(raw string) string {
		conn, err := net.DialTimeout("tcp", proxyAddr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(conn, raw)
		reply, _ := io.ReadAll(conn)
		return string(reply)
	}
	if reply := send("CONNECT other.example:443 HTTP/1.1\r\nHost: other.example:443\r\n\r\n"); !strings.Contains(reply, "403") {
		t.Fatalf("other target reply = %q", reply)
	}
	if proxy.RejectClass() != FailureTargetNotApproved {
		t.Fatalf("other target class = %q", proxy.RejectClass())
	}

	proxy2, err := startLoginEgressProxy(cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy2.Close()
	plainConn, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy2.URL(), "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer plainConn.Close()
	_, _ = io.WriteString(plainConn, "GET http://example.test/ HTTP/1.1\r\nHost: example.test\r\n\r\n")
	_, _ = io.ReadAll(plainConn)
	if proxy2.RejectClass() != FailureTargetNotApproved {
		t.Fatalf("plain HTTP class = %q", proxy2.RejectClass())
	}

	cfgBad := cfg
	cfgBad.ResolveHostIP = func(string) ([]string, error) { return []string{"10.0.0.5"}, nil }
	proxy3, err := startLoginEgressProxy(cfgBad, target)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy3.Close()
	conn3, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy3.URL(), "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn3.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn3, "CONNECT example.test:443 HTTP/1.1\r\nHost: example.test:443\r\n\r\n")
	reply3, _ := io.ReadAll(conn3)
	_ = conn3.Close()
	if !strings.Contains(string(reply3), "403") || proxy3.RejectClass() != FailureTargetNotApproved {
		t.Fatalf("private resolution reply=%q class=%q", reply3, proxy3.RejectClass())
	}
}

func TestApplyLoginProxyEnvironmentRemovesAllProxyAndNoProxyVars(t *testing.T) {
	env := applyLoginProxyEnvironment([]string{
		"PATH=/bin", "HTTP_PROXY=http://evil", "http_proxy=http://evil2", "HTTPS_PROXY=http://evil3",
		"ALL_PROXY=socks5://evil", "NO_PROXY=*", "no_proxy=localhost", "MULTICA_SERVER_URL=https://x",
	}, "http://127.0.0.1:1234")
	joined := strings.Join(env, "\n")
	if strings.Contains(joined, "evil") || strings.Contains(joined, "NO_PROXY") || strings.Contains(joined, "no_proxy") {
		t.Fatalf("proxy env not sanitized: %v", env)
	}
	countHTTP, countHTTPS := 0, 0
	for _, e := range env {
		if e == "HTTP_PROXY=http://127.0.0.1:1234" {
			countHTTP++
		}
		if e == "HTTPS_PROXY=http://127.0.0.1:1234" {
			countHTTPS++
		}
	}
	if countHTTP != 1 || countHTTPS != 1 {
		t.Fatalf("loopback proxy not set exactly once: %v", env)
	}
}

func TestInheritedTokenFileOverrideAndSourceLabel(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg.withDefaults()
	alt := filepath.Join(env.dir, "alt-token")
	if err := os.WriteFile(alt, []byte("pat-alt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.PATSecretFile = alt
	cfg.Env = func(string) string { return "" }
	token, source, ok := inheritedToken(cfg, ProfileConfig{})
	if !ok || token != "pat-alt" || source != "secret_file" {
		t.Fatalf("inheritedToken = %q %q %v", token, source, ok)
	}
	sources := collectExternalSources(cfg, ProfileConfig{})
	if !sources.SecretFile {
		t.Fatal("alternate token file not reported configured")
	}
	if got := sourceLabelFor(cfg, "secret_file"); got != alt {
		t.Fatalf("source label = %q, want actual file %q", got, alt)
	}
	if strings.Contains(sourceLabelFor(cfg, "secret_file"), "pat-alt") {
		t.Fatal("source label leaked token content")
	}
}

func TestEffectiveRecordDerivedFromActualProfileIncludingCrashMissingEffective(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-effective")
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	if err := os.WriteFile(profilePath, []byte(`{"token":"pat-effective","server_url":"https://example.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Effective != nil {
		t.Fatal("test precondition: Effective should be nil")
	}
	profileCfg, _ := readProfileConfig(env.cfg.Home, profile)
	if got := srv.runtime.effectiveRecord(snapshot, profileCfg); got == nil {
		t.Fatal("profile matching Saved was not recognized as effective after crash")
	}
	view := srv.runtime.pageView()
	if !view.Effective.Active || view.Status.State != MulticaStateDaemonError && view.Status.State != MulticaStateRunning && view.Status.State != MulticaStateRestart {
		t.Fatalf("effective view=%+v status=%+v", view.Effective, view.Status)
	}
	if err := os.WriteFile(profilePath, []byte(`{"token":"other-pat","server_url":"https://example.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	profileCfg, _ = readProfileConfig(env.cfg.Home, profile)
	if got := srv.runtime.effectiveRecord(snapshot, profileCfg); got != nil {
		t.Fatal("profile token mismatch was still treated as effective")
	}
	view = srv.runtime.pageView()
	if view.Effective.Active || view.Status.State != MulticaStateNeedLogin {
		t.Fatalf("mismatch view effective=%+v status=%s", view.Effective, view.Status.State)
	}
}

func TestWorkspaceAndDaemonEnvironmentUsesEffectiveTargetOnlyInTakeover(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg.withDefaults()
	cfg.Environ = func() []string {
		return []string{
			"PATH=/bin", "MULTICA_TOKEN=leak", "MULTICA_TOKEN_FILE=/leak", "MULTICA_SERVER_URL=https://inherited.example",
			"HOME=/root",
		}
	}
	target, _ := ParseCredentialTarget("https://effective.example")
	ws := workspaceCLIEnv(cfg, ConnectionModeTakeover, target)
	joined := strings.Join(ws, "\n")
	if strings.Contains(joined, "leak") || strings.Contains(joined, "inherited.example") || strings.Contains(joined, "MULTICA_TOKEN") {
		t.Fatalf("takeover workspace env leaked inherited vars: %v", ws)
	}
	if !strings.Contains(joined, "MULTICA_SERVER_URL=https://effective.example") {
		t.Fatalf("takeover workspace env missing effective target: %v", ws)
	}
	inherited := workspaceCLIEnv(cfg, ConnectionModeInherited, target)
	if !strings.Contains(strings.Join(inherited, "\n"), "MULTICA_SERVER_URL=https://inherited.example") {
		t.Fatalf("inherited env changed: %v", inherited)
	}
	daemonEnv := daemonEnvironment(cfg, ConnectionModeTakeover, target)
	daemonJoined := strings.Join(daemonEnv, "\n")
	if strings.Contains(daemonJoined, "leak") || strings.Contains(daemonJoined, "inherited.example") {
		t.Fatalf("takeover daemon env leaked inherited vars: %v", daemonEnv)
	}
	if !strings.Contains(daemonJoined, "MULTICA_SERVER_URL=https://effective.example") {
		t.Fatalf("takeover daemon env missing effective target: %v", daemonEnv)
	}
}

func TestConfirmTokensBindSessionActionPayloadModeRevisionAndDaemonInstance(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	clock := &testClock{t: now}
	mgr := NewConfirmManager(clock.Now)
	base := ConfirmBinding{SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 1}
	token, err := mgr.Issue(base)
	if err != nil {
		t.Fatal(err)
	}
	if got := mgr.Consume(token, ConfirmBinding{SessionID: "other", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 1}); got != ConfirmInvalid {
		t.Fatalf("cross-session consume = %v", got)
	}
	if got := mgr.Consume(token, ConfirmBinding{SessionID: "sess-1", Action: "restore", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 1}); got != ConfirmInvalid {
		t.Fatalf("cross-action consume = %v", got)
	}
	for name, changed := range map[string]ConfirmBinding{
		"revision":        {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 3, DaemonInstance: 1},
		"mode":            {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "disabled", Revision: 2, DaemonInstance: 1},
		"daemon instance": {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 2},
	} {
		if got := mgr.Consume(token, changed); got != ConfirmStale {
			t.Fatalf("%s changed consume = %v, want stale", name, got)
		}
		// stale consumption invalidates the token
		if got := mgr.Consume(token, base); got != ConfirmInvalid {
			t.Fatalf("token still usable after stale consume: %v", got)
		}
		token, _ = mgr.Issue(base)
	}
	mgr.Cancel("sess-1", token)
	if got := mgr.Consume(token, base); got != ConfirmInvalid {
		t.Fatalf("cancelled token consume = %v", got)
	}
	token, _ = mgr.Issue(base)
	clock.Advance(confirmTokenTTL + time.Second)
	if got := mgr.Consume(token, base); got != ConfirmInvalid {
		t.Fatalf("expired token consume = %v", got)
	}
	token, _ = mgr.Issue(base)
	mgr.DeleteSession("sess-1")
	if got := mgr.Consume(token, base); got != ConfirmInvalid {
		t.Fatalf("session-deleted token consume = %v", got)
	}
	token, _ = mgr.Issue(base)
	if got := mgr.Consume(token, base); got != ConfirmOK {
		t.Fatalf("valid consume = %v", got)
	}
	if got := mgr.Consume(token, base); got != ConfirmInvalid {
		t.Fatalf("replayed token consume = %v", got)
	}
}

func TestSaveRejectsAddressChangeWithoutNewPATAndClearKeepsLastLogin(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-one")
	last := &ResultSummary{At: time.Now().UTC().Format(time.RFC3339Nano), Status: "成功", Detail: "old login"}
	if err := srv.runtime.store.PutLastLogin(last); err != nil {
		t.Fatal(err)
	}
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	if err := os.WriteFile(profilePath, []byte(`{"token":"pat-one","server_url":"https://example.test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: "https://other.test", PAT: ""}); err == nil {
		t.Fatal("address change without PAT succeeded")
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.LastLogin == nil || snapshot.LastLogin.Detail != "old login" {
		t.Fatal("failed save changed LastLogin")
	}
	savedTarget, _ := ParseCredentialTarget("https://example.test")
	if snapshot.Connections.Multica.Saved.Target != savedTarget {
		t.Fatal("failed address change modified saved target")
	}
	// Same-target save must keep LastLogin even though it clears step results.
	srv.runtime.ops.ClearResults()
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: "https://example.test", PAT: ""}); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.LastLogin == nil || snapshot.LastLogin.Detail != "old login" {
		t.Fatal("save cleared LastLogin")
	}
}

func TestFakeMulticaHelper(t *testing.T) {
	if os.Getenv("FAKE_MULTICA_HELPER") != "1" {
		return
	}
	args := os.Args
	for i, a := range args {
		if a == "--" {
			args = args[i+1:]
			break
		}
	}
	isLogin := false
	profile := "main"
	for i, a := range args {
		if a == "login" {
			isLogin = true
		}
		if a == "--profile" && i+1 < len(args) {
			profile = args[i+1]
		}
	}
	mode := os.Getenv("FAKE_MODE")
	logPath := os.Getenv("FAKE_LOG")
	if !isLogin {
		if mode == "daemon-exit" {
			child := exec.Command("sleep", "30")
			child.SysProcAttr = &syscall.SysProcAttr{Setpgid: false}
			if err := child.Start(); err != nil {
				os.Exit(2)
			}
			if logPath != "" {
				_ = os.WriteFile(logPath+".child", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			}
			os.Exit(1)
		}
		os.Exit(0)
	}
	pat, _ := io.ReadAll(os.Stdin)
	patText := strings.TrimSpace(string(pat))
	leak := false
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "MULTICA_TOKEN=") || strings.HasPrefix(entry, "MULTICA_TOKEN_FILE=") {
			leak = true
		}
		if strings.Contains(entry, patText) && patText != "" {
			leak = true
		}
	}
	proxyURL := os.Getenv("HTTPS_PROXY")
	serverURL := os.Getenv("MULTICA_SERVER_URL")
	if logPath != "" {
		_ = os.WriteFile(logPath, []byte(fmt.Sprintf("pat_len=%d leak=%t proxy=%s server=%s stdin=%t", len(patText), leak, proxyURL, serverURL, len(patText) > 0)), 0o600)
	}
	connect := func(hostport string) {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return
		}
		conn, err := net.DialTimeout("tcp", u.Host, 2*time.Second)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", hostport, hostport)
		_, _ = bufio.NewReader(conn).ReadString('\n')
	}
	switch mode {
	case "tunnel":
		u, _ := url.Parse(serverURL)
		hostport := u.Host
		if u.Port() == "" {
			hostport = u.Hostname() + ":443"
		}
		connect(hostport)
	case "other":
		connect("other.example:443")
	case "badresolve":
		u, _ := url.Parse(serverURL)
		hostport := u.Host
		if u.Port() == "" {
			hostport = u.Hostname() + ":443"
		}
		connect(hostport)
	case "sleep":
		child := exec.Command("sleep", "30")
		if err := child.Start(); err == nil && logPath != "" {
			_ = os.WriteFile(logPath+".child", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		time.Sleep(600 * time.Millisecond)
	}
	dir := filepath.Join(os.Getenv("HOME"), ".multica", "profiles", profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		os.Exit(2)
	}
	raw, _ := json.Marshal(map[string]any{"token": patText, "server_url": serverURL, "user": "synthetic"})
	if err := os.WriteFile(filepath.Join(dir, "config.json"), raw, 0o600); err != nil {
		os.Exit(2)
	}
	os.Exit(0)
}

func fakeMulticaWrapper(t *testing.T, env *testEnv, mode string) (logPath string, target CredentialTarget, stopListener func()) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	stop := func() { _ = ln.Close() }
	port := ln.Addr().(*net.TCPAddr).Port
	target, err = ParseCredentialTarget(fmt.Sprintf("https://example.test:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	// The proxy dials the approved resolved address; accept one tunnel.
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func() { _ = conn.Close() }()
		}
	}()
	logPath = filepath.Join(env.dir, "fake-multica.log")
	script := filepath.Join(env.dir, "fake-multica")
	body := fmt.Sprintf("#!/bin/sh\nFAKE_MULTICA_HELPER=1 exec %q -test.run='^TestFakeMulticaHelper$' -- \"$@\"\n", bin)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.AllowedTargets = []string{target.String()}
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	env.cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", ln.Addr().String())
	}
	env.cfg.Environ = func() []string {
		return []string{
			"PATH=/usr/bin:/bin", "FAKE_MODE=" + mode, "FAKE_LOG=" + logPath,
			"MULTICA_TOKEN=inherited-secret", "MULTICA_TOKEN_FILE=/leak",
			"HTTP_PROXY=http://evil.invalid", "NO_PROXY=*",
		}
	}
	env.cfg.Env = func(string) string { return "" }
	return logPath, target, stop
}

func originalProfile(t *testing.T, env *testEnv, target CredentialTarget) (string, []byte) {
	t.Helper()
	path, _ := profileConfigPath(env.cfg.Home, "main")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(fmt.Sprintf(`{"token":"old-pat","server_url":%q,"theme":"dark"}`, target.String()))
	if err := os.WriteFile(path, raw, 0o640); err != nil {
		t.Fatal(err)
	}
	return path, raw
}

func TestLoginExecTunnelsOnlyThroughProxyAndNeverLeaksPAT(t *testing.T) {
	srv, env := startBEnv(t, nil)
	logPath, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	saveTestConnection(t, srv, target.String(), "pat-new")
	profilePath, _ := originalProfile(t, env, target)
	if failure := srv.runtime.loginExec(ConnectionModeTakeover, target, "pat-new", "", "main", nil); failure != nil {
		t.Fatalf("loginExec failed: %+v", failure)
	}
	raw, _ := os.ReadFile(logPath)
	logText := string(raw)
	if !strings.Contains(logText, "leak=false") || !strings.Contains(logText, "stdin=true") {
		t.Fatalf("fake CLI observed leaked PAT or missing stdin: %s", logText)
	}
	if !strings.Contains(logText, "proxy=http://127.0.0.1:") || strings.Contains(logText, "evil") {
		t.Fatalf("proxy environment wrong: %s", logText)
	}
	if !strings.Contains(logText, "server="+target.String()) {
		t.Fatalf("effective target missing from login env: %s", logText)
	}
	profileRaw, _ := os.ReadFile(profilePath)
	if !strings.Contains(string(profileRaw), `"token":"pat-new"`) || !strings.Contains(string(profileRaw), `"theme":"dark"`) {
		t.Fatalf("profile merge wrong: %s", profileRaw)
	}
	info, _ := os.Stat(profilePath)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("profile mode changed: %o", info.Mode().Perm())
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Effective == nil || snapshot.LastLogin == nil || snapshot.LastLogin.Status != "成功" {
		t.Fatalf("state not updated after login: effective=%v last=%v", snapshot.Connections.Multica.Effective, snapshot.LastLogin)
	}
}

func TestLoginExecRejectsIgnoredProxyOtherTargetAndResolutionFailureWithoutTouchingProfile(t *testing.T) {
	cases := []struct {
		name   string
		mode   string
		want   string
		mutate func(*Config)
		noCLI  bool
	}{
		{name: "ignored proxy", mode: "ignore", want: FailureCLI},
		{name: "other target", mode: "other", want: FailureTargetNotApproved},
		{name: "proxy resolution failure", mode: "badresolve", want: FailureNetwork, mutate: func(cfg *Config) {
			calls := 0
			cfg.ResolveHostIP = func(string) ([]string, error) {
				calls++
				if calls == 1 {
					return []string{"93.184.216.34"}, nil
				}
				return nil, errors.New("synthetic dns failure")
			}
		}},
		{name: "pre-cli resolution failure", mode: "ignore", want: FailureNetwork, noCLI: true, mutate: func(cfg *Config) {
			cfg.ResolveHostIP = func(string) ([]string, error) { return nil, errors.New("synthetic dns failure") }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			logPath, target, stop := fakeMulticaWrapper(t, env, tc.mode)
			defer stop()
			if tc.mutate != nil {
				tc.mutate(&env.cfg)
			}
			srv.Close()
			restarted, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			defer restarted.Close()
			saveTestConnection(t, restarted, target.String(), "pat-saved")
			profilePath, before := originalProfile(t, env, target)
			infoBefore, _ := os.Stat(profilePath)
			failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-attempt", "", "main", nil)
			if failure == nil || failure.Class != tc.want {
				t.Fatalf("failure = %+v, want class %q", failure, tc.want)
			}
			after, _ := os.ReadFile(profilePath)
			if !bytes.Equal(before, after) {
				t.Fatalf("original profile changed on failure: %s", after)
			}
			infoAfter, _ := os.Stat(profilePath)
			if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
				t.Fatal("profile mtime changed on failure")
			}
			if tc.noCLI {
				if _, statErr := os.Stat(logPath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatal("CLI was invoked despite pre-login target resolution failure")
				}
			}
			snapshot, _ := restarted.runtime.store.Snapshot()
			if snapshot.Connections.Multica.Effective != nil {
				t.Fatal("failed login became effective")
			}
			// Failure metadata must never include the PAT or raw CLI output.
			payload, _ := json.Marshal(failure)
			if strings.Contains(string(payload), "pat-attempt") || strings.Contains(string(payload), "pat-saved") {
				t.Fatalf("failure leaked PAT: %s", payload)
			}
		})
	}
}

func TestLoginExecTimeoutKillsProcessGroup(t *testing.T) {
	srv, env := startBEnv(t, nil)
	logPath, target, stop := fakeMulticaWrapper(t, env, "sleep")
	defer stop()
	env.cfg.LoginTimeout = 250 * time.Millisecond
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-timeout", "", "main", nil)
	if failure == nil || failure.Class != FailureTimeout {
		t.Fatalf("timeout failure = %+v", failure)
	}
	var pid int
	for i := 0; i < 30; i++ {
		raw, readErr := os.ReadFile(logPath + ".child")
		if readErr == nil {
			pid, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
			if pid > 0 {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if pid <= 0 {
		t.Skip("helper did not record its child pid in time")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("child process %d survived login timeout", pid)
}

func TestLoginAsyncConflictAndOperationMutexAreRechecked(t *testing.T) {
	srv, env := startBEnv(t, nil)
	logPath, target, stop := fakeMulticaWrapper(t, env, "sleep")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-mutex")
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	original := []byte(fmt.Sprintf(`{"token":"old","server_url":%q}`, target.String()))
	if err := os.WriteFile(profilePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	session, csrf := newBAPISession(t, restarted)
	// A second session's write is rejected while login holds the operation mutex.
	code, confirm := apiJSONCall(t, restarted, session, csrf, http.MethodPost, "/api/multica/login/confirm", map[string]any{"interrupt_daemon": false, "only_step1": true})
	if code != http.StatusOK {
		t.Fatalf("login confirm status=%d body=%v", code, confirm)
	}
	token, _ := confirm["confirm_token"].(string)
	code, started := apiJSONCall(t, restarted, session, csrf, http.MethodPost, "/api/multica/login", map[string]any{"confirm_token": token, "interrupt_daemon": false, "only_step1": true})
	if code != http.StatusAccepted {
		t.Fatalf("login start status=%d body=%v", code, started)
	}
	opID, _ := started["operation_id"].(string)
	if opID == "" {
		t.Fatalf("missing operation id: %v", started)
	}
	// Wait until fake CLI has started (its log appears or child pid exists);
	// while it sleeps, another session's save gets 409 from the mutex.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(logPath); statErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	code, saveResp := apiJSONCall(t, restarted, session, csrf, http.MethodPost, "/api/multica/connection/save", map[string]any{"target": target.String(), "pat": "pat-second"})
	if code != http.StatusConflict {
		t.Fatalf("concurrent save status=%d body=%v", code, saveResp)
	}
	// Simulate a concurrent state change from outside the mutex; the async
	// login must not write profile or start daemon and must report conflict.
	if err := restarted.runtime.store.Update(func(state *State) error {
		state.LastSync = &ResultSummary{At: "now", Status: "synthetic"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(4 * time.Second)
	var finalStatus string
	var lastCode int
	var lastOp map[string]any
	for time.Now().Before(deadline) {
		lastCode, lastOp = apiJSONCall(t, restarted, session, csrf, http.MethodGet, "/api/multica/operations/"+opID, nil)
		status, _ := lastOp["status"].(string)
		if status == "conflict" {
			finalStatus = status
			break
		}
		if status == "success" || status == "failed" {
			t.Fatalf("login finished despite revision change: %v", lastOp)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if finalStatus != "conflict" {
		t.Fatalf("login never reported conflict; final status=%q lastCode=%d lastOp=%v", finalStatus, lastCode, lastOp)
	}
	raw, _ := os.ReadFile(profilePath)
	if !bytes.Equal(raw, original) {
		t.Fatalf("conflict wrote profile: %s", raw)
	}
	view := restarted.runtime.pageView()
	if view.Daemon.Running {
		t.Fatal("conflict started daemon")
	}
}

func TestDaemonStartUsesEffectiveTargetAndCleansGrandchildBeforeRestart(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg.withDefaults()
	logPath := filepath.Join(env.dir, "daemon.log")
	script := filepath.Join(env.dir, "fake-multica")
	body := "#!/bin/sh\necho \"$MULTICA_SERVER_URL\" > " + logPath + "\nif [ \"$3\" = \"daemon\" ]; then\n  (sleep 30) &\n  echo $! > " + logPath + ".child\n  exit 1\nfi\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.MulticaCLI = script
	cfg.Environ = func() []string {
		return []string{"PATH=/usr/bin:/bin", "MULTICA_TOKEN=leak", "MULTICA_TOKEN_FILE=/leak", "MULTICA_SERVER_URL=https://inherited.example"}
	}
	cfg.DaemonStartGrace = 200 * time.Millisecond
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://effective.example")
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer runner.Stop(time.Second)
	// The short-lived daemon script exits immediately; wait for its cleanup and
	// verify the grandchild is gone before Start may report not running.
	deadline := time.Now().Add(3 * time.Second)
	var childPID int
	for time.Now().Before(deadline) {
		raw, readErr := os.ReadFile(logPath + ".child")
		if readErr == nil {
			childPID, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
		}
		if !runner.Running() && childPID > 0 {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if runner.Running() {
		t.Fatal("daemon script exited but runner still reports running")
	}
	if childPID <= 0 {
		t.Fatal("grandchild pid not recorded")
	}
	if err := syscall.Kill(childPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("grandchild %d still alive after daemon exit was recorded", childPID)
	}
	logged, _ := os.ReadFile(logPath)
	if strings.TrimSpace(string(logged)) != target.String() || strings.Contains(string(logged), "leak") {
		t.Fatalf("daemon env server url = %q, want effective target", logged)
	}
}

func TestWorkspaceSelectionSixCasesAndManualChange(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "workspaces.json")
	switchLog := filepath.Join(t.TempDir(), "switch.log")
	script := filepath.Join(t.TempDir(), "fake-ws-multica")
	body := "#!/bin/sh\n" +
		"if [ \"$3\" = \"workspace\" ] && [ \"$4\" = \"list\" ]; then cat " + listPath + "; exit 0; fi\n" +
		"if [ \"$3\" = \"workspace\" ] && [ \"$4\" = \"switch\" ]; then echo \"$5|$MULTICA_SERVER_URL\" >> " + switchLog + "; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, env := startBEnv(t, func(env *testEnv) {
		env.cfg.MulticaCLI = script
		env.cfg.Environ = func() []string {
			return []string{"PATH=/usr/bin:/bin", "MULTICA_TOKEN=leak", "MULTICA_SERVER_URL=https://inherited.example"}
		}
	})
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-ws")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":"pat-ws","server_url":%q}`, target.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	writeList := func(raw string) {
		if err := os.WriteFile(listPath, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		_ = os.Remove(switchLog)
		_ = srv.runtime.store.Update(func(st *State) error { st.Runtime.DefaultWorkspace = ""; return nil })
		srv.runtime.setWorkspaceState(workspaceState{})
	}
	// 0 workspaces.
	reset()
	writeList(`{"workspaces":[]}`)
	res := srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	if res.Failure != nil || res.Message != "已登录，暂无可访问工作区" {
		t.Fatalf("zero workspace result = %+v", res)
	}
	if _, err := os.Stat(switchLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("switch invoked for zero workspaces")
	}
	// specified available.
	reset()
	writeList(`{"workspaces":[{"id":"w1","slug":"alpha"},{"id":"w2","slug":"beta"}]}`)
	_ = srv.runtime.store.Update(func(st *State) error { st.Runtime.DefaultWorkspace = "alpha"; return nil })
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	if res.Failure != nil {
		t.Fatalf("specified available: %+v", res)
	}
	raw, _ := os.ReadFile(switchLog)
	if strings.TrimSpace(string(raw)) != "alpha|"+target.String() {
		t.Fatalf("specified switch log = %q", raw)
	}
	// specified unavailable -> hint and reselect.
	reset()
	writeList(`{"workspaces":[{"id":"w1","slug":"alpha"}]}`)
	_ = srv.runtime.store.Update(func(st *State) error { st.Runtime.DefaultWorkspace = "missing"; return nil })
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	ws := srv.runtime.workspaceView()
	if res.Failure != nil || !res.NeedsReselect || !ws.SpecifiedUnavailable || !strings.Contains(ws.Message, "指定的工作区不可用") {
		t.Fatalf("specified unavailable result=%+v state=%+v", res, ws)
	}
	// one workspace auto selected.
	reset()
	writeList(`{"workspaces":[{"id":"only","slug":"only"}]}`)
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	snapshot, _ := srv.runtime.store.Snapshot()
	if res.Failure != nil || snapshot.Runtime.DefaultWorkspace != "only" || !strings.Contains(res.Message, "自动选择") {
		t.Fatalf("single auto result=%+v default=%q", res, snapshot.Runtime.DefaultWorkspace)
	}
	// multiple workspaces leave default unset.
	reset()
	writeList(`{"workspaces":[{"id":"w1","slug":"alpha"},{"id":"w2","slug":"beta"}]}`)
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	snapshot, _ = srv.runtime.store.Snapshot()
	if res.Failure != nil || snapshot.Runtime.DefaultWorkspace != "" || !strings.Contains(res.Message, "存在多个工作区") {
		t.Fatalf("multiple result=%+v default=%q", res, snapshot.Runtime.DefaultWorkspace)
	}
	if _, err := os.Stat(switchLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("switch invoked for multiple workspaces without selection")
	}
	// manual change preview old/new then persist.
	preview, err := srv.runtime.previewWorkspaceChange("beta")
	if err != nil || preview.Old != "" || preview.New != "beta" || !preview.Changed {
		t.Fatalf("manual preview = %+v err=%v", preview, err)
	}
	if err := srv.runtime.changeWorkspace("beta"); err != nil {
		t.Fatalf("manual change: %v", err)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.Runtime.DefaultWorkspace != "beta" {
		t.Fatalf("manual default = %q", snapshot.Runtime.DefaultWorkspace)
	}
	if _, err := srv.runtime.previewWorkspaceChange("unknown"); err == nil {
		t.Fatal("preview accepted workspace outside queried list")
	}
}

func TestLoopbackTargetsRejectedEvenWhenAllowlisted(t *testing.T) {
	for _, raw := range []string{"https://127.0.0.1", "https://[::1]", "https://localhost", "https://LOCALHOST:8443"} {
		cfg := Config{Env: func(string) string { return "" }, AllowedTargets: []string{raw}}
		if _, err := ValidateMulticaTarget(cfg, raw); err == nil {
			t.Errorf("ValidateMulticaTarget accepted loopback target %s", raw)
		}
	}
	target, err := ParseCredentialTarget("https://localhost")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{ResolveHostIP: func(string) ([]string, error) { return []string{"127.0.0.1"}, nil }, AllowedTargets: []string{target.String()}}
	proxy, err := startLoginEgressProxy(cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy.URL(), "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn, "CONNECT localhost:443 HTTP/1.1\r\nHost: localhost:443\r\n\r\n")
	reply, _ := io.ReadAll(conn)
	_ = conn.Close()
	if !strings.Contains(string(reply), "403") || proxy.RejectClass() != FailureTargetNotApproved {
		t.Fatalf("loopback proxy reply=%q class=%q", reply, proxy.RejectClass())
	}
	// A DNS name resolving to loopback is also refused even if allowlisted.
	other, _ := ParseCredentialTarget("https://example.test")
	cfg2 := Config{ResolveHostIP: func(string) ([]string, error) { return []string{"127.0.0.1"}, nil }, AllowedTargets: []string{other.String()}}
	if _, class, err := resolveMulticaTarget(cfg2, other); err == nil || class != FailureTargetNotApproved {
		t.Fatalf("loopback resolution result class=%q err=%v", class, err)
	}
}

func TestLoginEnvironmentStripsDebugAndWorkspaceOverride(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg.withDefaults()
	cfg.Environ = func() []string {
		return []string{"PATH=/bin", "MULTICA_DEBUG=1", "MULTICA_TOKEN=secret", "MULTICA_TOKEN_FILE=/x", "MULTICA_SERVER_URL=https://evil", "MULTICA_WORKSPACE_ID=ws-override", "HOME=/root"}
	}
	loginEnv := sanitizedLoginEnvironment(cfg, "/tmp/isolated")
	joined := strings.Join(loginEnv, "\n")
	if strings.Contains(joined, "MULTICA_DEBUG") || strings.Contains(joined, "MULTICA_TOKEN") || strings.Contains(joined, "MULTICA_SERVER_URL") || strings.Contains(joined, "MULTICA_WORKSPACE_ID") {
		t.Fatalf("login env retained forbidden variables: %v", loginEnv)
	}
	ws := workspaceCLIEnv(cfg, ConnectionModeTakeover, CredentialTarget{Scheme: "https", Host: "example.test", Port: 443, PathPrefix: "/"})
	if strings.Contains(strings.Join(ws, "\n"), "MULTICA_WORKSPACE_ID") {
		t.Fatalf("takeover workspace env retained MULTICA_WORKSPACE_ID: %v", ws)
	}
	daemon := daemonEnvironment(cfg, ConnectionModeTakeover, CredentialTarget{Scheme: "https", Host: "example.test", Port: 443, PathPrefix: "/"})
	if strings.Contains(strings.Join(daemon, "\n"), "MULTICA_WORKSPACE_ID") {
		t.Fatalf("takeover daemon env retained MULTICA_WORKSPACE_ID: %v", daemon)
	}
}

func TestDaemonStatusParsesUnknownProfileExitOneAndIgnoresUnknownKeys(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := "#!/bin/sh\necho '{\"known_profiles\":[],\"profile\":\"main\",\"status\":\"unknown_profile\",\"secret_extra\":\"do-not-print\"}'\nexit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	runner := NewDaemonRunner(cfg)
	summary, ok := runner.queryStatus(ConnectionModeTakeover, CredentialTarget{})
	if !ok || summary.Status != "unknown_profile" {
		t.Fatalf("queryStatus ok=%v summary=%+v", ok, summary)
	}
	if strings.Contains(summary.Status, "secret_extra") || strings.Contains(summary.Version, "secret_extra") {
		t.Fatalf("unknown response key leaked: %+v", summary)
	}
}

// Ensure sync package is used when adding concurrent tests later in this file.
var _ sync.Mutex
