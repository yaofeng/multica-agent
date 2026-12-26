package web

import (
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rawBrokerRequest(t *testing.T, socket, payload string) (magpieKeyResponse, error) {
	t.Helper()
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return magpieKeyResponse{}, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Write([]byte(payload)); err != nil {
		return magpieKeyResponse{}, err
	}
	var response magpieKeyResponse
	err = json.NewDecoder(conn).Decode(&response)
	return response, err
}

func startFakeKeyServer(t *testing.T, response magpieKeyResponse) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "fks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return startFakeKeyServerAt(t, filepath.Join(dir, "k.sock"), response)
}

func startFakeKeyServerAt(t *testing.T, path string, response magpieKeyResponse) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				var request magpieKeyRequest
				if err := json.NewDecoder(conn).Decode(&request); err != nil {
					return
				}
				_ = json.NewEncoder(conn).Encode(response)
			}(conn)
		}
	}()
	return path
}

func TestMagpieKeyBrokerPeerAndProtocolChecks(t *testing.T) {
	g := newMagpieTestGateway(t, magpieDefaultGatewayHandler(magpieTestQueryBody, magpieTestModelsBody))
	setup := setupTakeoverConfirmedSync(t, g, []string{"dsh", "codex"}, []string{"models", "mcp"}, "demo/base", false, nil)
	srv := setup.srv
	var broker *magpieKeyBroker
	socket := startTestKeyBroker(t, srv, 4242, func(b *magpieKeyBroker) { broker = b })

	response, err := requestMagpieKey(socket, "dsh")
	if err != nil || !response.Allowed || response.APIKey != syncTestKey {
		t.Fatalf("baseline broker response=%+v err=%v", response, err)
	}

	originalPeer := broker.peerIdentity
	originalParent := broker.processParent
	originalDaemon := broker.daemonPID
	defer func() {
		broker.peerIdentity = originalPeer
		broker.processParent = originalParent
		broker.daemonPID = originalDaemon
	}()

	cases := []struct {
		name      string
		configure func()
		request   func() error
	}{
		{
			name: "wrong uid",
			configure: func() {
				broker.peerIdentity = func(net.Conn) (magpieKeyPeer, bool) {
					return magpieKeyPeer{PID: os.Getpid(), UID: uint32(os.Getuid() + 1)}, true
				}
			},
			request: func() error { _, err := requestMagpieKey(socket, "dsh"); return err },
		},
		{
			name: "zero pid",
			configure: func() {
				broker.peerIdentity = func(net.Conn) (magpieKeyPeer, bool) {
					return magpieKeyPeer{PID: 0, UID: uint32(os.Getuid())}, true
				}
			},
			request: func() error { _, err := requestMagpieKey(socket, "dsh"); return err },
		},
		{
			name: "peer identity unavailable",
			configure: func() {
				broker.peerIdentity = func(net.Conn) (magpieKeyPeer, bool) { return magpieKeyPeer{}, false }
			},
			request: func() error { _, err := requestMagpieKey(socket, "dsh"); return err },
		},
		{
			name: "daemon pid unavailable",
			configure: func() {
				broker.peerIdentity = originalPeer
				broker.daemonPID = func() (int, bool) { return 0, false }
			},
			request: func() error { _, err := requestMagpieKey(socket, "dsh"); return err },
		},
		{
			name: "caller is not a daemon descendant",
			configure: func() {
				broker.daemonPID = originalDaemon
				broker.processParent = func(int) (int, bool) { return 0, false }
			},
			request: func() error { _, err := requestMagpieKey(socket, "dsh"); return err },
		},
		{
			name: "unsupported tool",
			configure: func() {
				broker.processParent = originalParent
			},
			request: func() error { _, err := requestMagpieKey(socket, "claude"); return err },
		},
		{
			name:      "malformed json",
			configure: func() {},
			request: func() error {
				_, err := rawBrokerRequest(t, socket, "{not-json")
				return err
			},
		},
		{
			name:      "unsupported protocol version",
			configure: func() {},
			request: func() error {
				_, err := rawBrokerRequest(t, socket, `{"version":2,"tool":"dsh"}`)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.configure()
			if err := tc.request(); err == nil {
				t.Fatal("request unexpectedly succeeded")
			}
		})
	}

	broker.peerIdentity = originalPeer
	broker.processParent = originalParent
	broker.daemonPID = originalDaemon
	response, err = requestMagpieKey(socket, "codex")
	if err != nil || !response.Allowed || response.APIKey != syncTestKey {
		t.Fatalf("restored broker response=%+v err=%v", response, err)
	}
}

func TestNewMagpieKeyBrokerResolvesDaemonPIDLazily(t *testing.T) {
	srv, _ := startBEnv(t, nil)
	srv.runtime.magpieKeyDaemonPID = nil
	// DaemonRunner.Start calls beforeStart while holding its own lock. Broker
	// construction must not call DaemonRunner.PID() synchronously.
	srv.runtime.daemon.mu.Lock()
	done := make(chan struct{})
	go func() {
		_ = newMagpieKeyBroker(srv.runtime, "/tmp/unused-key.sock")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		srv.runtime.daemon.mu.Unlock()
		t.Fatal("newMagpieKeyBroker deadlocked while daemon lock was held")
	}
	srv.runtime.daemon.mu.Unlock()
}

func TestIsProcessDescendant(t *testing.T) {
	parents := map[int]int{10: 9, 9: 8, 8: 7, 7: 1, 20: 20, 30: 31, 31: 30}
	parentOf := func(pid int) (int, bool) {
		parent, ok := parents[pid]
		return parent, ok
	}
	if !isProcessDescendant(10, 7, parentOf) {
		t.Fatal("direct descendant chain not recognized")
	}
	if isProcessDescendant(10, 20, parentOf) {
		t.Fatal("unrelated process recognized as descendant")
	}
	if isProcessDescendant(20, 20, parentOf) {
		t.Fatal("self-parent cycle recognized as descendant")
	}
	if isProcessDescendant(30, 7, parentOf) {
		t.Fatal("parent cycle recognized as descendant")
	}
	if isProcessDescendant(0, 7, parentOf) || isProcessDescendant(10, 0, parentOf) {
		t.Fatal("invalid pid recognized as descendant")
	}
	if isProcessDescendant(10, 7, nil) {
		t.Fatal("nil parent lookup recognized as descendant")
	}
}

func TestMagpieKeyBrokerSocketSafety(t *testing.T) {
	if err := prepareMagpieKeySocket(""); err == nil {
		t.Fatal("empty socket path accepted")
	}
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o700); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := prepareMagpieKeySocket(filepath.Join(linkDir, "k.sock")); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("symlinked socket dir error = %v", err)
	}
	regular := filepath.Join(realDir, "regular")
	if err := os.WriteFile(regular, []byte("not a socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareMagpieKeySocket(regular); err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatalf("regular file socket path error = %v", err)
	}

	// A stale socket left by a crashed process is replaced safely.
	staleDir, err := os.MkdirTemp("/tmp", "mks")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(staleDir) })
	stalePath := filepath.Join(staleDir, "k.sock")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: stalePath, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	listener.SetUnlinkOnClose(false)
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stalePath); err != nil {
		t.Fatalf("stale socket not left behind: %v", err)
	}
	broker := &magpieKeyBroker{path: stalePath}
	if err := broker.start(); err != nil {
		t.Fatalf("start over stale socket: %v", err)
	}
	t.Cleanup(broker.close)
	info, err := os.Lstat(stalePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, want 600", info.Mode().Perm())
	}
	dirInfo, err := os.Stat(staleDir)
	if err != nil {
		t.Fatal(err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("socket dir mode = %o, want 700", dirInfo.Mode().Perm())
	}
	broker.close()
	if _, err := os.Lstat(stalePath); !os.IsNotExist(err) {
		t.Fatalf("socket not removed on close: %v", err)
	}
}

func TestPrepareToolWrapperEnvironmentAndFallback(t *testing.T) {
	toolDir := t.TempDir()
	fakeCodex := filepath.Join(toolDir, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	baseEnv := []string{
		"PATH=" + toolDir,
		"MAGPIE_API_KEY=sk-old-compose-key",
		"MAGPIE_BASE_URL=https://old.example",
		"MULTICA_DEBUG=1",
	}

	t.Run("no socket strips inherited key and still execs", func(t *testing.T) {
		target, argv, env, err := prepareToolWrapper("codex", []string{"--version"}, baseEnv, nil, "")
		if err != nil {
			t.Fatalf("prepareToolWrapper: %v", err)
		}
		if target != fakeCodex || argv[0] != fakeCodex || argv[1] != "--version" {
			t.Fatalf("target=%q argv=%v", target, argv)
		}
		joined := strings.Join(env, "\n")
		for _, forbidden := range []string{"MAGPIE_API_KEY", "MAGPIE_BASE_URL", "MULTICA_DEBUG", "sk-old-compose-key", "old.example"} {
			if strings.Contains(joined, forbidden) {
				t.Fatalf("env retained %q: %v", forbidden, env)
			}
		}
	})

	t.Run("denied broker response strips inherited key", func(t *testing.T) {
		socket := startFakeKeyServer(t, magpieKeyResponse{Version: 1, Allowed: false, Reason: "blocked"})
		envIn := append(append([]string(nil), baseEnv...), MagpieKeySocketEnv+"="+socket)
		target, _, env, err := prepareToolWrapper("codex", nil, envIn, nil, "")
		if err != nil || target != fakeCodex {
			t.Fatalf("target=%q err=%v", target, err)
		}
		joined := strings.Join(env, "\n")
		if strings.Contains(joined, "MAGPIE_API_KEY") || strings.Contains(joined, "sk-old-compose-key") {
			t.Fatalf("denied wrapper leaked key: %v", env)
		}
	})

	t.Run("invalid secret is not injected", func(t *testing.T) {
		for _, secret := range []string{"", "   ", "line1\nline2", "bad\x00key"} {
			socket := startFakeKeyServer(t, magpieKeyResponse{Version: 1, Allowed: true, APIKey: secret, BaseURL: "https://magpie.example"})
			envIn := append(append([]string(nil), baseEnv...), MagpieKeySocketEnv+"="+socket)
			_, _, env, err := prepareToolWrapper("codex", nil, envIn, nil, "")
			if err != nil {
				t.Fatalf("prepareToolWrapper secret=%q: %v", secret, err)
			}
			if joined := strings.Join(env, "\n"); strings.Contains(joined, "MAGPIE_API_KEY") {
				t.Fatalf("invalid secret %q injected: %v", secret, env)
			}
		}
	})

	t.Run("unsupported protocol version is not injected", func(t *testing.T) {
		socket := startFakeKeyServer(t, magpieKeyResponse{Version: 2, Allowed: true, APIKey: "sk-new-key", BaseURL: "https://magpie.example"})
		envIn := append(append([]string(nil), baseEnv...), MagpieKeySocketEnv+"="+socket)
		_, _, env, err := prepareToolWrapper("codex", nil, envIn, nil, "")
		if err != nil {
			t.Fatalf("prepareToolWrapper: %v", err)
		}
		if joined := strings.Join(env, "\n"); strings.Contains(joined, "MAGPIE_API_KEY") || strings.Contains(joined, "sk-new-key") {
			t.Fatalf("wrong-version response injected: %v", env)
		}
	})

	t.Run("unsafe base URL is not injected but key is", func(t *testing.T) {
		socket := startFakeKeyServer(t, magpieKeyResponse{Version: 1, Allowed: true, APIKey: "sk-new-key", BaseURL: "https://magpie.example\nX-Evil: 1"})
		envIn := append(append([]string(nil), baseEnv...), MagpieKeySocketEnv+"="+socket)
		_, _, env, err := prepareToolWrapper("codex", nil, envIn, nil, "")
		if err != nil {
			t.Fatalf("prepareToolWrapper: %v", err)
		}
		joined := strings.Join(env, "\n")
		if !strings.Contains(joined, "MAGPIE_API_KEY=sk-new-key") {
			t.Fatalf("valid key missing: %v", env)
		}
		if strings.Contains(joined, "MAGPIE_BASE_URL") || strings.Contains(joined, "X-Evil") {
			t.Fatalf("unsafe base URL injected: %v", env)
		}
	})

	t.Run("unsupported tool", func(t *testing.T) {
		if _, _, _, err := prepareToolWrapper("claude", nil, baseEnv, nil, ""); err == nil {
			t.Fatal("unsupported tool accepted")
		}
	})

	t.Run("findRealTool skips self symlink", func(t *testing.T) {
		selfDir := t.TempDir()
		self := filepath.Join(selfDir, "multica-codex-wrapper")
		if err := os.WriteFile(self, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		firstDir := t.TempDir()
		if err := os.Symlink(self, filepath.Join(firstDir, "codex")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}
		secondDir := t.TempDir()
		realTool := filepath.Join(secondDir, "codex")
		if err := os.WriteFile(realTool, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		env := []string{"PATH=" + firstDir + string(os.PathListSeparator) + secondDir}
		found, err := findRealTool("codex", env, nil, self)
		if err != nil {
			t.Fatalf("findRealTool: %v", err)
		}
		if found != realTool {
			t.Fatalf("findRealTool = %q, want %q", found, realTool)
		}
		if _, err := findRealTool("codex", []string{"PATH=" + firstDir}, nil, self); err == nil {
			t.Fatal("findRealTool accepted only the wrapper symlink")
		}
	})
}

func TestPrepareToolWrapperFindsDefaultSocketWithoutTaskEnv(t *testing.T) {
	toolDir := t.TempDir()
	fakeCodex := filepath.Join(toolDir, "codex")
	if err := os.WriteFile(fakeCodex, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	home, err := os.MkdirTemp("/tmp", "mkh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	defaultSocket := filepath.Join(RuntimeContractForHome(home).Dir, RuntimeMagpieKeySocketName)
	startFakeKeyServerAt(t, defaultSocket, magpieKeyResponse{
		Version: 1, Allowed: true, APIKey: "sk-default-socket-key", BaseURL: "https://magpie.example",
	})

	// Simulate the real Multica task environment: MULTICA_* variables are
	// stripped, so the wrapper must find the broker through the user's home.
	envIn := []string{
		"HOME=" + home,
		"PATH=" + toolDir,
		"MAGPIE_API_KEY=sk-old-compose-key",
		"MAGPIE_BASE_URL=https://old.example",
		"MULTICA_DEBUG=1",
	}
	target, _, childEnv, err := prepareToolWrapper("codex", []string{"--version"}, envIn, nil, "")
	if err != nil {
		t.Fatalf("prepareToolWrapper: %v", err)
	}
	if target != fakeCodex {
		t.Fatalf("target = %q, want %q", target, fakeCodex)
	}
	joined := strings.Join(childEnv, "\n")
	if !strings.Contains(joined, "MAGPIE_API_KEY=sk-default-socket-key") {
		t.Fatalf("wrapper did not use default socket: %v", childEnv)
	}
	if !strings.Contains(joined, "MAGPIE_BASE_URL=https://magpie.example") {
		t.Fatalf("wrapper missing broker base URL: %v", childEnv)
	}
	for _, forbidden := range []string{"sk-old-compose-key", "old.example", "MULTICA_DEBUG"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("wrapper env retained %q: %v", forbidden, childEnv)
		}
	}

	// An explicit socket path still wins over the default location.
	explicitSocket := startFakeKeyServer(t, magpieKeyResponse{
		Version: 1, Allowed: true, APIKey: "sk-explicit-socket-key", BaseURL: "https://explicit.example",
	})
	explicitEnv := append(append([]string(nil), envIn...), MagpieKeySocketEnv+"="+explicitSocket)
	_, _, childEnv, err = prepareToolWrapper("codex", nil, explicitEnv, nil, "")
	if err != nil {
		t.Fatalf("prepareToolWrapper explicit: %v", err)
	}
	joined = strings.Join(childEnv, "\n")
	if !strings.Contains(joined, "MAGPIE_API_KEY=sk-explicit-socket-key") || strings.Contains(joined, "sk-default-socket-key") {
		t.Fatalf("explicit socket did not take precedence: %v", childEnv)
	}

	// A missing default socket fails closed: no key and no Compose fallback.
	emptyHome, err := os.MkdirTemp("/tmp", "mkh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(emptyHome) })
	_, _, childEnv, err = prepareToolWrapper("codex", nil, []string{
		"HOME=" + emptyHome,
		"PATH=" + toolDir,
		"MAGPIE_API_KEY=sk-old-compose-key",
	}, nil, "")
	if err != nil {
		t.Fatalf("prepareToolWrapper missing socket: %v", err)
	}
	if joined := strings.Join(childEnv, "\n"); strings.Contains(joined, "MAGPIE_API_KEY") || strings.Contains(joined, "sk-old-compose-key") {
		t.Fatalf("missing socket leaked inherited key: %v", childEnv)
	}

	candidates := wrapperHomeCandidates([]string{"HOME=" + home})
	if len(candidates) == 0 || candidates[0] != home {
		t.Fatalf("wrapperHomeCandidates = %v, want %q first", candidates, home)
	}
}

func TestEnvironmentValueAndWrapperSecretValidation(t *testing.T) {
	env := []string{"MAGPIE_API_KEY=first", "OTHER=1", "MAGPIE_API_KEY=second"}
	if got := environmentValue(env, "MAGPIE_API_KEY"); got != "second" {
		t.Fatalf("environmentValue = %q, want last value", got)
	}
	if got := environmentValue(env, "MISSING"); got != "" {
		t.Fatalf("missing environmentValue = %q", got)
	}
	if validWrapperSecret("") || validWrapperSecret("  ") || validWrapperSecret("a\nb") || validWrapperSecret("a\x00b") {
		t.Fatal("invalid wrapper secret accepted")
	}
	if !validWrapperSecret("sk-valid") {
		t.Fatal("valid wrapper secret rejected")
	}
}
