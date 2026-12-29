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
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

func TestRuntimeGateReadsTakeoverMarkerAfterAcquiringLock(t *testing.T) {
	home := t.TempDir()
	paths := RuntimeContractForHome(home)
	if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeInherited); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(home, "ran")
	injected := false
	var stderr bytes.Buffer
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMultica, Profile: "main",
		Argv: []string{"/bin/sh", "-c", "touch " + ran}, Stderr: &stderr,
		afterLock: func() {
			if holder, err := AcquireRuntimeLock(home); err == nil {
				holder.Release()
				t.Errorf("runtime.lock was not held when afterLock ran")
				return
			}
			if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeTakeover); err != nil {
				t.Errorf("write takeover marker after lock: %v", err)
				return
			}
			injected = true
		},
	})
	if !injected {
		t.Fatal("afterLock hook did not run after runtime.lock was acquired")
	}
	if code == 0 {
		t.Fatalf("gate allowed after takeover marker was written after lock acquisition; stderr=%s", stderr.String())
	}
	if !strings.Contains(stderr.String(), "已由 Web 接管") {
		t.Fatalf("gate warning missing takeover reason: %s", stderr.String())
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("blocked command ran")
	}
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

func TestRuntimeGateNonBusyLockErrorDescribesActualError(t *testing.T) {
	home := t.TempDir()
	paths := RuntimeContractForHome(home)
	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(paths.Lock, 0o700); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMultica, Profile: "main", Argv: []string{"true"}, Stdout: &stdout, Stderr: &stderr,
	})
	if code != 1 {
		t.Fatalf("non-busy lock error code = %d stderr=%s", code, stderr.String())
	}
	msg := stderr.String()
	if !strings.Contains(msg, "运行锁不可用") || !strings.Contains(msg, "not a regular file") {
		t.Fatalf("non-busy lock error did not describe actual error: %s", msg)
	}
	if strings.Contains(msg, "另一个入口持有运行锁") {
		t.Fatalf("non-busy lock error claimed another entry holds the lock: %s", msg)
	}
	stderr.Reset()
	code = RunRuntimeGate(RuntimeGateOptions{
		Home: home, Service: ServiceMagpie, Profile: "main", RenderOnly: true, Stdout: &stdout, Stderr: &stderr,
	})
	if code != 0 {
		t.Fatalf("non-busy render-only code = %d stderr=%s", code, stderr.String())
	}
	msg = stderr.String()
	if !strings.Contains(msg, "运行锁不可用") || !strings.Contains(msg, "not a regular file") || !strings.Contains(msg, "跳过 Magpie 渲染") || strings.Contains(msg, "另一个入口持有运行锁") {
		t.Fatalf("render-only non-busy lock error = %s", msg)
	}
}

func TestRuntimeGateRenderOnlyEntrypointArgsFreeAndBusy(t *testing.T) {
	home := t.TempDir()
	renderLog := filepath.Join(home, "render.log")
	render := filepath.Join(home, "render.sh")
	if err := os.WriteFile(render, []byte("#!/bin/sh\necho rendered >> "+renderLog+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// These are the exact arguments scripts/entrypoint.sh passes for a custom
	// command when MAGPIE_BASE_URL is set: no trailing "--".
	args := []string{"--render-only", "--service", "magpie", "--profile", "main", "--render-command", render}
	cfg := Config{Home: home}

	var stdout, stderr bytes.Buffer
	cfg.Stdout, cfg.Stderr = &stdout, &stderr
	if code := RunGate(cfg, args); code != 0 {
		t.Fatalf("render-only free lock code = %d stderr=%s", code, stderr.String())
	}
	if raw, err := os.ReadFile(renderLog); err != nil || strings.TrimSpace(string(raw)) != "rendered" {
		t.Fatalf("render command was not called on free lock: %v %q", err, raw)
	}

	holder, err := AcquireRuntimeLock(home)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	stdout.Reset()
	stderr.Reset()
	if code := RunGate(cfg, args); code != 0 {
		t.Fatalf("render-only busy lock code = %d stderr=%s", code, stderr.String())
	}
	if raw, err := os.ReadFile(renderLog); err != nil || strings.TrimSpace(string(raw)) != "rendered" {
		t.Fatalf("render command ran on busy lock: %v %q", err, raw)
	}
	if !strings.Contains(stderr.String(), "跳过 Magpie 渲染") {
		t.Fatalf("missing busy skip warning: %s", stderr.String())
	}
	if strings.Contains(stderr.String(), "missing -- command") {
		t.Fatalf("stderr kept parser error: %s", stderr.String())
	}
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

func TestRuntimeGateForwardsSIGTERMToChildProcessGroup(t *testing.T) {
	home := t.TempDir()
	ready := filepath.Join(home, "ready")
	termLog := filepath.Join(home, "term.log")
	script := fmt.Sprintf(`START_PPID="$(ps -o ppid= -p $$ | tr -d ' ')"
trap 'echo term > %q; exit 0' TERM
touch %q
while :; do
  kill -0 "$START_PPID" 2>/dev/null || exit 1
  sleep 0.05
done
`, termLog, ready)
	done := make(chan int, 1)
	go func() {
		done <- RunRuntimeGate(RuntimeGateOptions{
			Home: home, Service: ServiceMultica, Profile: "main",
			Argv: []string{"/bin/sh", "-c", script}, Stdin: bytes.NewReader(nil),
			Stdout: io.Discard, Stderr: io.Discard,
		})
	}()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("gate exit = %d, want 0 after child TERM trap", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gate did not return after SIGTERM")
	}
	raw, err := os.ReadFile(termLog)
	if err != nil || strings.TrimSpace(string(raw)) != "term" {
		t.Fatalf("child process group did not receive SIGTERM: %v %q", err, raw)
	}
}

func TestRuntimeGatePTYHelper(t *testing.T) {
	if os.Getenv("GATE_PTY_HELPER") != "1" {
		return
	}
	if os.Getenv("GATE_PTY_LOCK_ONLY") == "1" {
		lock, err := AcquireRuntimeLock(os.Getenv("GATE_PTY_HOME"))
		if err != nil {
			fmt.Fprintln(os.Stderr, "LOCK_FAIL")
			os.Exit(2)
		}
		_ = lock.Release()
		fmt.Fprintln(os.Stdout, "LOCK_OK")
		os.Exit(0)
	}
	argv := []string{"/bin/sh"}
	switch os.Getenv("GATE_PTY_MODE") {
	case "read":
		argv = []string{"/bin/sh", "-c", os.Getenv("GATE_PTY_CMD")}
	case "file":
		argv = []string{os.Getenv("GATE_PTY_CMD")}
	case "probe":
		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintln(os.Stderr, "NO_EXE")
			os.Exit(2)
		}
		argv = []string{exe, "-test.run=^TestRuntimeGatePTYChildForegroundProbe$"}
	}
	code := RunRuntimeGate(RuntimeGateOptions{
		Home: os.Getenv("GATE_PTY_HOME"), Service: ServiceMultica, Profile: "main",
		Argv: argv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
	})
	os.Exit(code)
}

func TestTerminalIOCTLRetriesAreBounded(t *testing.T) {
	original := terminalIOCTLCall
	t.Cleanup(func() { terminalIOCTLCall = original })

	calls := 0
	terminalIOCTLCall = func(int, uintptr, *int32) syscall.Errno {
		calls++
		return syscall.EINTR
	}
	if _, ok := terminalForegroundPgrp(0); ok {
		t.Fatal("TIOCGPGRP should fail after bounded EINTR retries")
	}
	if calls != maxTerminalIOCTLAttempts {
		t.Fatalf("TIOCGPGRP attempts = %d, want %d", calls, maxTerminalIOCTLAttempts)
	}

	calls = 0
	if err := setTerminalForegroundPgrp(0, 7); !errors.Is(err, syscall.EINTR) {
		t.Fatalf("TIOCSPGRP err = %v, want EINTR after bounded attempts", err)
	}
	if calls != maxTerminalIOCTLAttempts {
		t.Fatalf("TIOCSPGRP attempts = %d, want %d", calls, maxTerminalIOCTLAttempts)
	}

	calls = 0
	terminalIOCTLCall = func(_ int, request uintptr, value *int32) syscall.Errno {
		calls++
		if calls == 1 {
			return syscall.EINTR
		}
		if request == uintptr(syscall.TIOCGPGRP) {
			*value = 42
		}
		return 0
	}
	if pgrp, ok := terminalForegroundPgrp(0); !ok || pgrp != 42 || calls != 2 {
		t.Fatalf("TIOCGPGRP retry result = (%d, %v), calls=%d; want (42, true), 2", pgrp, ok, calls)
	}
	calls = 0
	terminalIOCTLCall = func(_ int, _ uintptr, _ *int32) syscall.Errno {
		calls++
		if calls == 1 {
			return syscall.EINTR
		}
		return 0
	}
	if err := setTerminalForegroundPgrp(0, 7); err != nil || calls != 2 {
		t.Fatalf("TIOCSPGRP retry err=%v calls=%d, want nil and 2", err, calls)
	}
}

func TestRuntimeGateKeepsTTYForegroundForChildInputAndInteractiveExit(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name  string
		mode  string
		cmd   string
		input string
		want  string
	}{
		{name: "child read receives terminal input", mode: "read", cmd: `printf "READY\n"; read -r line; echo "GOT:$line"`, input: "hello\n", want: "GOT:hello"},
		{name: "interactive shell reads and exits", mode: "shell", input: "echo SHELL_OK\nexit\n", want: "SHELL_OK"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			env := append(os.Environ(),
				"GATE_PTY_HELPER=1",
				"GATE_PTY_HOME="+home,
				"GATE_PTY_MODE="+tc.mode,
				"GATE_PTY_CMD="+tc.cmd,
			)
			master, cmd := startPTYTestProcess(t, exe, []string{"-test.run=^TestRuntimeGatePTYHelper$"}, env)
			out, err, timedOut := runPTYTestProcess(t, master, cmd, []byte(tc.input), 5*time.Second)
			if timedOut || err != nil || !strings.Contains(out, tc.want) {
				t.Fatalf("pty gate run failed: timeout=%v err=%v output=%q", timedOut, err, out)
			}
		})
	}
}

func TestRuntimeGatePTYChildForegroundProbe(t *testing.T) {
	if os.Getenv("GATE_PTY_CHILD_PROBE") != "1" {
		return
	}
	self := syscall.Getpgrp()
	fg, ok := terminalForegroundPgrp(0)
	leader, _ := strconv.Atoi(os.Getenv("GATE_PTY_LEADER_PGRP"))
	match := ok && int(fg) == self
	distinct := leader != 0 && self != leader
	fmt.Printf("PTY_CHILD_FG_MATCH=%d\n", secondBool(match))
	fmt.Printf("PTY_CHILD_DISTINCT=%d\n", secondBool(distinct))
	if !match || !distinct {
		t.Fatalf("child foreground control failed: self=%d fg=%d ok=%v leader=%d", self, fg, ok, leader)
	}
}

func secondBool(v bool) int {
	if v {
		return 1
	}
	return 0
}

func runPTYFixtureGate(exe string, env []string) (string, int) {
	cmd := exec.Command(exe, "-test.run=^TestRuntimeGatePTYHelper$")
	cmd.Env = env
	cmd.Stdin = os.Stdin
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return string(out), exitErr.ExitCode()
	}
	return string(out), -1
}

func TestRuntimeGatePTYFailedStartFixture(t *testing.T) {
	if os.Getenv("GATE_PTY_FAILED_FIXTURE") != "1" {
		return
	}
	home := os.Getenv("GATE_PTY_HOME")
	exe := os.Getenv("GATE_PTY_EXE")
	bad := os.Getenv("GATE_PTY_BAD")
	leader := syscall.Getpgrp()
	leaderEnv := fmt.Sprintf("GATE_PTY_LEADER_PGRP=%d", leader)

	// Control: a successful gate child receives the terminal foreground; after
	// it exits the fixture's original foreground process group is restored.
	controlEnv := append(os.Environ(),
		"GATE_PTY_HELPER=1",
		"GATE_PTY_HOME="+home,
		"GATE_PTY_MODE=probe",
		"GATE_PTY_CHILD_PROBE=1",
		leaderEnv,
	)
	controlOut, controlRC := runPTYFixtureGate(exe, controlEnv)
	controlFG, controlFGOK := terminalForegroundPgrp(0)
	fmt.Printf("CONTROL_RC=%d\n", controlRC)
	fmt.Printf("CONTROL_FG_MATCH=%d\n", secondBool(controlFGOK && controlFG == int32(leader)))
	fmt.Printf("CONTROL_OUT=%s\n", strings.TrimSpace(controlOut))

	failEnv := append(os.Environ(),
		"GATE_PTY_HELPER=1",
		"GATE_PTY_HOME="+home,
		"GATE_PTY_MODE=file",
		"GATE_PTY_CMD="+bad,
	)
	gateOut, gateRC := runPTYFixtureGate(exe, failEnv)
	gateFG, gateFGOK := terminalForegroundPgrp(0)
	lockEnv := append(os.Environ(),
		"GATE_PTY_HELPER=1",
		"GATE_PTY_HOME="+home,
		"GATE_PTY_LOCK_ONLY=1",
	)
	lockCmd := exec.Command(exe, "-test.run=^TestRuntimeGatePTYHelper$")
	lockCmd.Env = lockEnv
	lockOut, lockErr := lockCmd.CombinedOutput()
	lockRC := 0
	if lockErr != nil {
		var exitErr *exec.ExitError
		if errors.As(lockErr, &exitErr) {
			lockRC = exitErr.ExitCode()
		} else {
			lockRC = -1
		}
	}
	fmt.Printf("GATE_RC=%d\n", gateRC)
	fmt.Printf("FG_MATCH=%d\n", secondBool(gateFGOK && gateFG == int32(leader)))
	fmt.Printf("LOCK_RC=%d\n", lockRC)
	fmt.Printf("LOCK_OUT=%s\n", strings.TrimSpace(string(lockOut)))
	fmt.Printf("GATE_OUT=%s\n", strings.TrimSpace(gateOut))
	os.Exit(0)
}

func TestRuntimeGateRestoresTerminalWhenChildStartFails(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	badCommand := filepath.Join(home, "missing-interpreter.sh")
	if err := os.WriteFile(badCommand, []byte("#!/nonexistent/multica-gate-test-interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"GATE_PTY_FAILED_FIXTURE=1",
		"GATE_PTY_HOME="+home,
		"GATE_PTY_EXE="+exe,
		"GATE_PTY_BAD="+badCommand,
	)
	master, cmd := startPTYTestProcess(t, exe, []string{"-test.run=^TestRuntimeGatePTYFailedStartFixture$"}, env)
	out, err, timedOut := runPTYTestProcess(t, master, cmd, nil, 8*time.Second)
	text := string(out)
	if timedOut || err != nil {
		t.Fatalf("pty failed-start run failed: timeout=%v err=%v output=%q", timedOut, err, text)
	}
	for _, want := range []string{
		"PTY_CHILD_FG_MATCH=1",
		"PTY_CHILD_DISTINCT=1",
		"CONTROL_RC=0",
		"CONTROL_FG_MATCH=1",
		"GATE_RC=1",
		"FG_MATCH=1",
		"LOCK_RC=0",
		"LOCK_OUT=LOCK_OK",
		"无法启动旧入口命令",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("pty failed-start output missing %q: %q", want, text)
		}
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
	if !view.Status.LockHeld || view.Status.LockMessage != "另一个入口持有运行锁；当前页面只读，不会登录、不会启动 daemon。请等待另一个入口结束后重启服务。" {
		t.Fatalf("page does not report lock held: %+v", view.Status)
	}
	if got := view.LockBannerBody(); got != "当前不会登录、不会启动 daemon、不会修改凭据。请等待另一个入口结束后重启服务。" {
		t.Fatalf("lock banner body = %q", got)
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
	saved := `"saved":{"target":{"scheme":"https","host":"example.test","port":443,"path_prefix":"/"},"profile":"main","credential_field":"pat","credential_version":1}`
	effective := `"effective":{"target":{"scheme":"https","host":"example.test","port":443,"path_prefix":"/"},"profile":"main","credential_field":"pat","credential_version":1}`
	takeoverPrefix := `{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + saved
	valid := takeoverPrefix + `}}`
	if _, err := ParseRuntimeModePending([]byte(valid)); err != nil {
		t.Fatalf("valid v2 pending rejected: %v", err)
	}
	validCleanup := `"cleanup":{"profile":"main","token_digest":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`
	for _, raw := range []string{
		`{"version":1,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + saved + `}}`,
		`{"version":2,"service":"multica","baseline_revision":2,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + saved + `}}`,
		takeoverPrefix + `,"extra":1}}`,
		`{"version":2,"service":"sync","baseline_revision":1,"target_revision":2,"mode":"disabled","snapshot":{"mode":"disabled"}}`,
		// Duplicate keys and case aliases at top and nested levels.
		`{"version":2,"service":"multica","service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + saved + `}}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover","mode":"takeover",` + saved + `}}`,
		`{"Version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + saved + `}}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"Mode":"takeover",` + saved + `}}`,
		// Impossible combinations: takeover cannot delete credentials, cleanup
		// requires a disabled Multica transaction that deletes credentials,
		// deletion is only valid for disabled/inherited targets, and Magpie
		// takeover snapshots require matching saved/effective records.
		takeoverPrefix + `,"delete_credentials":true}}`,
		takeoverPrefix + `,` + validCleanup + `}}`,
		`{"version":2,"service":"magpie","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"},"delete_credentials":true}`,
		`{"version":2,"service":"magpie","baseline_revision":1,"target_revision":2,"mode":"disabled","snapshot":{"mode":"disabled"},"delete_credentials":true,` + validCleanup + `}`,
		`{"version":2,"service":"magpie","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + saved + `}}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"disabled","snapshot":{"mode":"disabled","saved":{"target":{"scheme":"https","host":"example.test","port":443,"path_prefix":"/"},"profile":"other","credential_field":"pat","credential_version":1}},"delete_credentials":true,` + validCleanup + `}`,
		// Multica shape rules: takeover needs Saved; disabled/inherited carry no records.
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"}}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover",` + effective + `}}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"disabled","snapshot":{"mode":"disabled",` + saved + `},"delete_credentials":true}`,
		`{"version":2,"service":"multica","baseline_revision":1,"target_revision":2,"mode":"inherited","snapshot":{"mode":"inherited",` + effective + `},"delete_credentials":true}`,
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

func sendProxyRawRequest(t *testing.T, proxy *loginEgressProxy, raw string) (*http.Response, string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy.URL(), "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read proxy response: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

func TestLoginProxyHTTPForwardingAllowlistRedirectAndReResolve(t *testing.T) {
	var mu sync.Mutex
	var hits int32
	var gotAuth, gotProxyAuth, gotPath, gotHost string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		mu.Lock()
		gotAuth = r.Header.Get("Authorization")
		gotProxyAuth = r.Header.Get("Proxy-Authorization")
		gotPath = r.URL.Path
		gotHost = r.Host
		mu.Unlock()
		if r.URL.Path == "/redirect" {
			w.Header().Set("Location", "http://evil.example/steal")
			w.WriteHeader(http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	upURL, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, portText, err := net.SplitHostPort(upURL.Host)
	if err != nil {
		t.Fatal(err)
	}
	port, _ := strconv.Atoi(portText)
	target, err := ParseCredentialTarget("http://magpie.test:" + portText)
	if err != nil {
		t.Fatal(err)
	}
	var dialMu sync.Mutex
	var dialAddrs []string
	dialCount := func() int {
		dialMu.Lock()
		defer dialMu.Unlock()
		return len(dialAddrs)
	}
	lastDialAddr := func() string {
		dialMu.Lock()
		defer dialMu.Unlock()
		if len(dialAddrs) == 0 {
			return ""
		}
		return dialAddrs[len(dialAddrs)-1]
	}
	cfg := Config{
		AllowedTargets: []string{target.String()},
		ResolveHostIP:  func(string) ([]string, error) { return []string{"203.0.113.10"}, nil },
		DialProxy: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialMu.Lock()
			dialAddrs = append(dialAddrs, addr)
			dialMu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, upURL.Host)
		},
	}

	proxy, err := startLoginEgressProxy(cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	resp, body := sendProxyRawRequest(t, proxy, fmt.Sprintf(
		"GET http://magpie.test:%s/v1/me HTTP/1.1\r\nHost: magpie.test:%s\r\nAuthorization: Bearer secret-pat\r\nProxy-Authorization: Basic c2VjcmV0\r\nProxy-Connection: keep-alive\r\nConnection: close\r\n\r\n",
		portText, portText))
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(body) != `{"ok":true}` {
		t.Fatalf("allowed HTTP forward status=%d body=%q", resp.StatusCode, body)
	}
	mu.Lock()
	if gotAuth != "Bearer secret-pat" || gotProxyAuth != "" || gotPath != "/v1/me" || gotHost != "magpie.test:"+portText {
		t.Fatalf("upstream saw auth=%q proxyAuth=%q path=%q host=%q", gotAuth, gotProxyAuth, gotPath, gotHost)
	}
	mu.Unlock()
	if !proxy.HadTunnel() || proxy.RejectClass() != "" {
		t.Fatalf("allowed HTTP forward tunnel=%v reject=%q", proxy.HadTunnel(), proxy.RejectClass())
	}
	if got := lastDialAddr(); got != net.JoinHostPort("203.0.113.10", portText) {
		t.Fatalf("forward dialed %q, want pinned resolved address", got)
	}
	proxy.Close()

	// Allowlisted private HTTP targets are forwarded to their resolved address.
	privateCfg := cfg
	privateCfg.ResolveHostIP = func(string) ([]string, error) { return []string{"10.0.0.5"}, nil }
	proxyPrivate, err := startLoginEgressProxy(privateCfg, target)
	if err != nil {
		t.Fatal(err)
	}
	hitsBefore := atomic.LoadInt32(&hits)
	resp, _ = sendProxyRawRequest(t, proxyPrivate, fmt.Sprintf(
		"GET http://magpie.test:%s/v1/me HTTP/1.1\r\nHost: magpie.test:%s\r\n\r\n", portText, portText))
	if resp.StatusCode != http.StatusOK || atomic.LoadInt32(&hits) != hitsBefore+1 {
		t.Fatalf("allowlisted private HTTP forward status=%d hits=%d", resp.StatusCode, atomic.LoadInt32(&hits))
	}
	if got := lastDialAddr(); got != net.JoinHostPort("10.0.0.5", portText) {
		t.Fatalf("private forward dialed %q", got)
	}
	proxyPrivate.Close()

	// Requests to other origins, other ports, HTTPS absolute URIs, CONNECT on an
	// HTTP target, origin-form requests, loopback targets, and unallowlisted
	// HTTP targets are all rejected before dialing. (A mismatched Host header
	// cannot redirect the dial: Go's proxy reader derives req.Host from the
	// absolute URI, and the upstream Host is the validated target.)
	unlistedCfg := cfg
	unlistedCfg.AllowedTargets = nil
	loopTarget, err := ParseCredentialTarget("http://127.0.0.1:" + portText)
	if err != nil {
		t.Fatal(err)
	}
	loopCfg := cfg
	loopCfg.AllowedTargets = []string{loopTarget.String()}
	allowedRaw := fmt.Sprintf("GET http://magpie.test:%s/v1/me HTTP/1.1\r\nHost: magpie.test:%s\r\n\r\n", portText, portText)
	rejectCases := []struct {
		name   string
		cfg    Config
		target CredentialTarget
		raw    string
	}{
		{"other host", cfg, target, fmt.Sprintf("GET http://evil.example:%s/steal HTTP/1.1\r\nHost: evil.example:%s\r\n\r\n", portText, portText)},
		{"other port", cfg, target, fmt.Sprintf("GET http://magpie.test:%d/steal HTTP/1.1\r\nHost: magpie.test:%d\r\n\r\n", port+1, port+1)},
		{"https absolute uri", cfg, target, fmt.Sprintf("GET https://magpie.test:%s/steal HTTP/1.1\r\nHost: magpie.test:%s\r\n\r\n", portText, portText)},
		{"connect on http target", cfg, target, fmt.Sprintf("CONNECT magpie.test:%s HTTP/1.1\r\nHost: magpie.test:%s\r\n\r\n", portText, portText)},
		{"origin form", cfg, target, fmt.Sprintf("GET /v1/me HTTP/1.1\r\nHost: magpie.test:%s\r\n\r\n", portText)},
		{"unallowlisted public http", unlistedCfg, target, allowedRaw},
		{"loopback http even allowlisted", loopCfg, loopTarget, fmt.Sprintf("GET http://127.0.0.1:%s/v1/me HTTP/1.1\r\nHost: 127.0.0.1:%s\r\n\r\n", portText, portText)},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			hitsBefore := atomic.LoadInt32(&hits)
			dialsBefore := dialCount()
			rejectProxy, startErr := startLoginEgressProxy(tc.cfg, tc.target)
			if startErr != nil {
				t.Fatal(startErr)
			}
			defer rejectProxy.Close()
			resp, _ := sendProxyRawRequest(t, rejectProxy, tc.raw)
			if resp.StatusCode != http.StatusForbidden || rejectProxy.RejectClass() != FailureTargetNotApproved {
				t.Fatalf("status=%d class=%q, want 403 %s", resp.StatusCode, rejectProxy.RejectClass(), FailureTargetNotApproved)
			}
			if atomic.LoadInt32(&hits) != hitsBefore || dialCount() != dialsBefore {
				t.Fatalf("rejected request reached upstream or dialer: hits=%d dials=%d", atomic.LoadInt32(&hits), dialCount())
			}
		})
	}

	// Redirects are returned without following, and the client's subsequent
	// cross-origin request is rejected by the proxy.
	redirectProxy, err := startLoginEgressProxy(cfg, target)
	if err != nil {
		t.Fatal(err)
	}
	defer redirectProxy.Close()
	hitsBefore = atomic.LoadInt32(&hits)
	resp, _ = sendProxyRawRequest(t, redirectProxy, fmt.Sprintf(
		"GET http://magpie.test:%s/redirect HTTP/1.1\r\nHost: magpie.test:%s\r\n\r\n", portText, portText))
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "http://evil.example/steal" {
		t.Fatalf("redirect status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}
	if atomic.LoadInt32(&hits) != hitsBefore+1 || redirectProxy.RejectClass() != "" {
		t.Fatalf("redirect was followed or rejected: hits=%d class=%q", atomic.LoadInt32(&hits), redirectProxy.RejectClass())
	}
	resp, _ = sendProxyRawRequest(t, redirectProxy, "GET http://evil.example/steal HTTP/1.1\r\nHost: evil.example\r\n\r\n")
	if resp.StatusCode != http.StatusForbidden || redirectProxy.RejectClass() != FailureTargetNotApproved {
		t.Fatalf("redirect follow-up status=%d class=%q", resp.StatusCode, redirectProxy.RejectClass())
	}
	if atomic.LoadInt32(&hits) != hitsBefore+1 {
		t.Fatalf("redirect follow-up reached upstream: hits=%d", atomic.LoadInt32(&hits))
	}

	// Every forwarded request re-resolves the target; a later loopback
	// resolution result is rejected before dialing.
	var resolveCalls int32
	rebindCfg := cfg
	rebindCfg.ResolveHostIP = func(string) ([]string, error) {
		if atomic.AddInt32(&resolveCalls, 1) == 1 {
			return []string{"203.0.113.10"}, nil
		}
		return []string{"127.0.0.1"}, nil
	}
	rebindProxy, err := startLoginEgressProxy(rebindCfg, target)
	if err != nil {
		t.Fatal(err)
	}
	defer rebindProxy.Close()
	hitsBefore = atomic.LoadInt32(&hits)
	resp, _ = sendProxyRawRequest(t, rebindProxy, allowedRaw)
	if resp.StatusCode != http.StatusOK || atomic.LoadInt32(&hits) != hitsBefore+1 {
		t.Fatalf("first rebound forward status=%d hits=%d", resp.StatusCode, atomic.LoadInt32(&hits))
	}
	resp, _ = sendProxyRawRequest(t, rebindProxy, allowedRaw)
	if resp.StatusCode != http.StatusForbidden || rebindProxy.RejectClass() != FailureTargetNotApproved || atomic.LoadInt32(&hits) != hitsBefore+1 {
		t.Fatalf("second rebound forward status=%d class=%q hits=%d", resp.StatusCode, rebindProxy.RejectClass(), atomic.LoadInt32(&hits))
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
	httpTarget, err := ParseCredentialTarget("http://effective.example:8080/base")
	if err != nil {
		t.Fatal(err)
	}
	httpWS := workspaceCLIEnv(cfg, ConnectionModeTakeover, httpTarget)
	httpWSJoined := strings.Join(httpWS, "\n")
	if !strings.Contains(httpWSJoined, "MULTICA_SERVER_URL=http://effective.example:8080/base") || strings.Contains(httpWSJoined, "inherited.example") {
		t.Fatalf("takeover HTTP workspace env = %v", httpWS)
	}
	httpDaemon := daemonEnvironment(cfg, ConnectionModeTakeover, httpTarget)
	httpDaemonJoined := strings.Join(httpDaemon, "\n")
	if !strings.Contains(httpDaemonJoined, "MULTICA_SERVER_URL=http://effective.example:8080/base") || strings.Contains(httpDaemonJoined, "inherited.example") {
		t.Fatalf("takeover HTTP daemon env = %v", httpDaemon)
	}
	inheritedHTTP := workspaceCLIEnv(cfg, ConnectionModeInherited, httpTarget)
	if !strings.Contains(strings.Join(inheritedHTTP, "\n"), "MULTICA_SERVER_URL=https://inherited.example") {
		t.Fatalf("inherited HTTP workspace env changed: %v", inheritedHTTP)
	}
}

func TestConfirmTokensBindSessionActionPayloadModeRevisionAndDaemonInstance(t *testing.T) {
	now := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)
	clock := &testClock{t: now}
	mgr := NewConfirmManager(clock.Now)
	base := ConfirmBinding{SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 1, DaemonRetained: true, DaemonRetainedInstance: 4}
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
		"revision":          {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 3, DaemonInstance: 1},
		"mode":              {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "disabled", Revision: 2, DaemonInstance: 1},
		"daemon instance":   {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 2, DaemonRetained: true, DaemonRetainedInstance: 4},
		"daemon retained":   {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 1, DaemonRetained: false, DaemonRetainedInstance: 4},
		"retained instance": {SessionID: "sess-1", Action: "clear", Payload: "r=false", Mode: "takeover", Revision: 2, DaemonInstance: 1, DaemonRetained: true, DaemonRetainedInstance: 5},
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
	if got := mgr.Cancel("sess-1", token); got != ConfirmCancelOK {
		t.Fatalf("valid cancel = %v, want cancelled", got)
	}
	if got := mgr.Consume(token, base); got != ConfirmInvalid {
		t.Fatalf("cancelled token consume = %v", got)
	}
	token, _ = mgr.Issue(base)
	if got := mgr.Cancel("other-session", token); got != ConfirmCancelFailed {
		t.Fatalf("cross-session cancel = %v, want failed", got)
	}
	if got := mgr.Consume(token, base); got != ConfirmOK {
		t.Fatalf("cross-session cancel consumed token: %v", got)
	}
	token, _ = mgr.Issue(base)
	clock.Advance(confirmTokenTTL + time.Second)
	if got := mgr.Cancel("sess-1", token); got != ConfirmCancelExpired {
		t.Fatalf("expired cancel = %v, want expired", got)
	}
	// Even after another request prunes expired records, cancel still reports
	// expiration rather than a generic cancel failure.
	token, _ = mgr.Issue(base)
	clock.Advance(confirmTokenTTL + time.Second)
	if _, err := mgr.Issue(base); err != nil {
		t.Fatal(err)
	}
	if got := mgr.Cancel("sess-1", token); got != ConfirmCancelExpired {
		t.Fatalf("pruned expired cancel = %v, want expired", got)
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
	case "redirect-http":
		u, _ := url.Parse(serverURL)
		plainHost := u.Hostname()
		pu, err := url.Parse(proxyURL)
		if err == nil {
			conn, dialErr := net.DialTimeout("tcp", pu.Host, 2*time.Second)
			if dialErr == nil {
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				_, _ = fmt.Fprintf(conn, "GET http://%s/api/me HTTP/1.1\r\nHost: %s\r\n\r\n", plainHost, plainHost)
				_, _ = io.ReadAll(conn)
				_ = conn.Close()
			}
		}
	case "http-forward":
		u, err := url.Parse(serverURL)
		pu, proxyErr := url.Parse(proxyURL)
		if err == nil && proxyErr == nil {
			conn, dialErr := net.DialTimeout("tcp", pu.Host, 2*time.Second)
			if dialErr == nil {
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				root := strings.TrimSuffix(u.String(), "/")
				_, _ = fmt.Fprintf(conn, "GET %s/api/me HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nConnection: close\r\n\r\n", root, u.Host, patText)
				resp, readErr := http.ReadResponse(bufio.NewReader(conn), nil)
				if readErr == nil && resp != nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
				}
				_ = conn.Close()
			}
		}
	case "http-redirect":
		u, err := url.Parse(serverURL)
		pu, proxyErr := url.Parse(proxyURL)
		if err == nil && proxyErr == nil {
			doGet := func(rawURL string) string {
				conn, dialErr := net.DialTimeout("tcp", pu.Host, 2*time.Second)
				if dialErr != nil {
					return "proxy-dial-error"
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				tu, parseErr := url.Parse(rawURL)
				if parseErr != nil {
					return "url-parse-error"
				}
				_, _ = fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", rawURL, tu.Host)
				resp, readErr := http.ReadResponse(bufio.NewReader(conn), nil)
				if readErr != nil || resp == nil {
					return "proxy-read-error"
				}
				defer resp.Body.Close()
				_, _ = io.Copy(io.Discard, resp.Body)
				return fmt.Sprintf("%d|%s", resp.StatusCode, resp.Header.Get("Location"))
			}
			first := doGet(strings.TrimSuffix(u.String(), "/") + "/redirect")
			second := ""
			if parts := strings.SplitN(first, "|", 2); len(parts) == 2 && parts[1] != "" {
				second = doGet(parts[1])
			}
			if logPath != "" {
				_ = os.WriteFile(logPath+".redirect", []byte(first+" "+second), 0o600)
			}
		}
	case "sleep":
		child := exec.Command("sleep", "30")
		if err := child.Start(); err == nil && logPath != "" {
			_ = os.WriteFile(logPath+".child", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		time.Sleep(600 * time.Millisecond)
	case "tunnel-sleep":
		u, _ := url.Parse(serverURL)
		hostport := u.Host
		if u.Port() == "" {
			hostport = u.Hostname() + ":443"
		}
		connect(hostport)
		time.Sleep(600 * time.Millisecond)
	}
	dir := filepath.Join(os.Getenv("HOME"), ".multica", "profiles", profile)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		os.Exit(2)
	}
	raw, _ := json.Marshal(map[string]any{"server_url": serverURL, "workspace_id": "ws-helper", "token": patText})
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
	env.cfg.ServerURL = ""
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
	raw := []byte(fmt.Sprintf(`{"token":"old-pat","server_url":%q,"workspace_id":"old-workspace","theme":"dark"}`, target.String()))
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
	if strings.Contains(string(profileRaw), "workspace_id") || strings.Contains(string(profileRaw), "old-workspace") {
		t.Fatalf("old or isolated workspace_id survived merge: %s", profileRaw)
	}
	info, _ := os.Stat(profilePath)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("profile mode changed: %o", info.Mode().Perm())
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Effective == nil || snapshot.LastLogin == nil || snapshot.LastLogin.Status != "成功" {
		t.Fatalf("state not updated after login: effective=%v last=%v", snapshot.Connections.Multica.Effective, snapshot.LastLogin)
	}
	if _, exists, loadErr := LoadRuntimeProfileRecovery(RuntimeContractForHome(env.cfg.Home).Recovery); loadErr != nil || exists {
		t.Fatalf("successful login left recovery record exists=%v err=%v", exists, loadErr)
	}
}

func TestMulticaConnectionAPIHTTPTargetAllowlist(t *testing.T) {
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{"http://allowed.example:8080/v1"}
		env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	})
	session, csrf := newBAPISession(t, srv)
	// Unlisted public HTTP preview and save are rejected with clear copy.
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/preview", map[string]any{"target": "http://public.example"})
	if code != http.StatusOK || payload["target_valid"] != false || payload["error"] != httpTargetAllowlistRequiredMessage {
		t.Fatalf("unlisted HTTP preview status=%d body=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/save", map[string]any{"target": "http://public.example", "pat": "pat-http"})
	if code != http.StatusBadRequest || payload["error"] != httpTargetAllowlistRequiredMessage {
		t.Fatalf("unlisted HTTP save status=%d body=%v", code, payload)
	}
	// Allowlisted HTTP preview normalizes and save succeeds, including display
	// and binding by scheme-aware canonical address.
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/preview", map[string]any{"target": "HTTP://Allowed.Example:8080/v1/"})
	if code != http.StatusOK || payload["target_valid"] != true || payload["normalized_after"] != "http://allowed.example:8080/v1" {
		t.Fatalf("allowlisted HTTP preview status=%d body=%v", code, payload)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/save", map[string]any{"target": "HTTP://Allowed.Example:8080/v1/", "pat": "pat-http"})
	if code != http.StatusOK {
		t.Fatalf("allowlisted HTTP save status=%d body=%v", code, payload)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Saved == nil || snapshot.Connections.Multica.Saved.Target != (CredentialTarget{Scheme: "http", Host: "allowed.example", Port: 8080, PathPrefix: "/v1"}) {
		t.Fatalf("saved HTTP target = %+v", snapshot.Connections.Multica.Saved)
	}
	// The same canonical host on HTTPS is a distinct binding and its
	// allowlist entry does not approve the HTTP target.
	otherSrv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.AllowedTargets = []string{"https://allowed.example:8080/v1"}
		env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	})
	otherSession, otherCSRF := newBAPISession(t, otherSrv)
	code, payload = apiJSONCall(t, otherSrv, otherSession, otherCSRF, http.MethodPost, "/api/multica/connection/preview", map[string]any{"target": "http://allowed.example:8080/v1"})
	if code != http.StatusOK || payload["target_valid"] != false || payload["error"] != httpTargetAllowlistRequiredMessage {
		t.Fatalf("https allowlist entry approved HTTP preview: status=%d body=%v", code, payload)
	}
}

func TestLoginExecHTTPTargetForwardAllowlistAndRedirectRejection(t *testing.T) {
	t.Run("allowlisted HTTP login forwards through proxy", func(t *testing.T) {
		var gotAuth, gotPath, gotHost string
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotAuth = r.Header.Get("Authorization")
			gotPath = r.URL.Path
			gotHost = r.Host
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()
		upURL, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, portText, err := net.SplitHostPort(upURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		srv, env := startBEnv(t, nil)
		logPath, _, stop := fakeMulticaWrapper(t, env, "http-forward")
		defer stop()
		target, err := ParseCredentialTarget("http://example.test:" + portText)
		if err != nil {
			t.Fatal(err)
		}
		env.cfg.AllowedTargets = []string{target.String()}
		env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"203.0.113.10"}, nil }
		var dialMu sync.Mutex
		var dials []string
		env.cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialMu.Lock()
			dials = append(dials, addr)
			dialMu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, upURL.Host)
		}
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		saveTestConnection(t, restarted, target.String(), "pat-http-login")
		profilePath, _ := originalProfile(t, env, target)
		if failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-http-login", "", "main", nil); failure != nil {
			t.Fatalf("HTTP loginExec failed: %+v", failure)
		}
		if gotAuth != "Bearer pat-http-login" || gotPath != "/api/me" || gotHost != "example.test:"+portText {
			t.Fatalf("HTTP upstream saw auth=%q path=%q host=%q", gotAuth, gotPath, gotHost)
		}
		dialMu.Lock()
		if len(dials) != 1 || dials[0] != net.JoinHostPort("203.0.113.10", portText) {
			t.Fatalf("HTTP login dials = %v", dials)
		}
		dialMu.Unlock()
		logText := string(mustReadFileBytes(t, logPath))
		if !strings.Contains(logText, "leak=false") || !strings.Contains(logText, "proxy=http://127.0.0.1:") || !strings.Contains(logText, "server="+target.String()) || strings.Contains(logText, "evil") {
			t.Fatalf("fake CLI log = %s", logText)
		}
		profileRaw := string(mustReadFileBytes(t, profilePath))
		if !strings.Contains(profileRaw, `"token":"pat-http-login"`) || !strings.Contains(profileRaw, `"server_url":"`+target.String()+`"`) {
			t.Fatalf("profile after HTTP login = %s", profileRaw)
		}
	})

	t.Run("unallowlisted public HTTP login rejected before CLI", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		logPath, _, stop := fakeMulticaWrapper(t, env, "http-forward")
		defer stop()
		target, err := ParseCredentialTarget("http://example.test:8080")
		if err != nil {
			t.Fatal(err)
		}
		env.cfg.AllowedTargets = nil
		env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
		var dialCalls int32
		env.cfg.DialProxy = func(context.Context, string, string) (net.Conn, error) {
			atomic.AddInt32(&dialCalls, 1)
			return nil, errors.New("unallowlisted HTTP login must not dial")
		}
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-http-reject", "", "main", nil)
		if failure == nil || failure.Class != FailureTargetNotApproved || failure.Reason != httpTargetAllowlistRequiredMessage || !strings.Contains(failure.NextStep, "MULTICA_WEB_ALLOWED_TARGETS") {
			t.Fatalf("unallowlisted HTTP login failure = %+v", failure)
		}
		if atomic.LoadInt32(&dialCalls) != 0 {
			t.Fatalf("unallowlisted HTTP login dialed %d times", atomic.LoadInt32(&dialCalls))
		}
		if _, statErr := os.Stat(logPath); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("unallowlisted HTTP login invoked CLI: log exists=%v err=%v", statErr == nil, statErr)
		}
	})

	t.Run("HTTP login redirect to other origin rejected", func(t *testing.T) {
		var hits int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&hits, 1)
			if r.URL.Path == "/redirect" {
				w.Header().Set("Location", "http://evil.example/steal")
				w.WriteHeader(http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()
		upURL, err := url.Parse(upstream.URL)
		if err != nil {
			t.Fatal(err)
		}
		_, portText, err := net.SplitHostPort(upURL.Host)
		if err != nil {
			t.Fatal(err)
		}
		srv, env := startBEnv(t, nil)
		logPath, _, stop := fakeMulticaWrapper(t, env, "http-redirect")
		defer stop()
		target, err := ParseCredentialTarget("http://example.test:" + portText)
		if err != nil {
			t.Fatal(err)
		}
		env.cfg.AllowedTargets = []string{target.String()}
		env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"203.0.113.10"}, nil }
		var dialCalls int32
		env.cfg.DialProxy = func(ctx context.Context, network, addr string) (net.Conn, error) {
			atomic.AddInt32(&dialCalls, 1)
			var d net.Dialer
			return d.DialContext(ctx, network, upURL.Host)
		}
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		saveTestConnection(t, restarted, target.String(), "pat-http-login")
		profilePath, before := originalProfile(t, env, target)
		failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-http-login", "", "main", nil)
		if failure == nil || failure.Class != FailureTargetNotApproved || !strings.Contains(failure.Reason, "未经核准") {
			t.Fatalf("HTTP redirect login failure = %+v", failure)
		}
		if atomic.LoadInt32(&hits) != 1 || atomic.LoadInt32(&dialCalls) != 1 {
			t.Fatalf("HTTP redirect login hits=%d dials=%d, want 1 each", atomic.LoadInt32(&hits), atomic.LoadInt32(&dialCalls))
		}
		if after := mustReadFileBytes(t, profilePath); !bytes.Equal(before, after) {
			t.Fatalf("profile changed after rejected redirect login: %s", after)
		}
		redirectLog := string(mustReadFileBytes(t, logPath+".redirect"))
		if !strings.HasPrefix(redirectLog, "302|http://evil.example/steal 403|") {
			t.Fatalf("redirect log = %q, want first 302 then follow-up 403", redirectLog)
		}
	})
}

func TestLoginExecInheritedPrivateDeployerTargetThroughProxyWithoutAllowlist(t *testing.T) {
	srv, env := startBEnv(t, nil)
	logPath, _, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	target, err := ParseCredentialTarget("https://10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	env.cfg.AllowedTargets = nil
	env.cfg.ServerURL = target.String()
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"10.0.0.5"}, nil }
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if failure := restarted.runtime.loginExec(ConnectionModeInherited, target, "pat-inherited-private", "", "main", nil); failure != nil {
		t.Fatalf("inherited private login failed: %+v", failure)
	}
	logText := string(mustReadFileBytes(t, logPath))
	if !strings.Contains(logText, "proxy=http://127.0.0.1:") || !strings.Contains(logText, "server="+target.String()) {
		t.Fatalf("inherited private login did not use egress proxy/target: %s", logText)
	}
	snapshot, _ := restarted.runtime.store.Snapshot()
	if snapshot.LastLogin == nil || snapshot.LastLogin.Status != "成功" {
		t.Fatalf("inherited login not recorded: %+v", snapshot.LastLogin)
	}
}

func mustReadFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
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
		{name: "same-host plaintext redirect", mode: "redirect-http", want: FailureTargetNotApproved},
		{name: "approved dial refused", mode: "tunnel", want: FailureNetwork, mutate: func(cfg *Config) {
			cfg.DialProxy = func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("dial tcp: connection refused")
			}
		}},
		{name: "proxy resolution failure", mode: "badresolve", want: FailureNetwork, mutate: func(cfg *Config) {
			calls := 0
			cfg.ResolveHostIP = func(string) ([]string, error) {
				calls++
				// ValidateMulticaTarget and the pre-CLI check resolve first;
				// the proxy's own resolution is the third call.
				if calls <= 2 {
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
	cfg.DaemonStartGrace = 2 * time.Second
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://effective.example")
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err == nil {
		t.Fatal("Start succeeded for a daemon that exited immediately")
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
	if runtime.GOOS == "linux" {
		if err := syscall.Kill(childPID, 0); !errors.Is(err, syscall.ESRCH) {
			t.Fatalf("grandchild %d still alive after daemon exit was recorded", childPID)
		}
	} else {
		if !runner.RetainedCleanup() {
			t.Fatal("platform without member identity did not retain unconfirmed process group")
		}
		if err := syscall.Kill(childPID, 0); err != nil {
			t.Fatalf("grandchild %d was signalled despite unconfirmed identity: %v", childPID, err)
		}
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		waitForTestCondition(t, 2*time.Second, "grandchild exits", func() bool {
			return errors.Is(syscall.Kill(childPID, 0), syscall.ESRCH)
		})
		if err := runner.Stop(time.Second); err != nil {
			t.Fatalf("retained cleanup after grandchild exit: %v", err)
		}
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
		// MULTICA_WORKSPACE must be ignored in takeover mode.
		env.cfg.DefaultWorkspace = "env-default"
		env.cfg.Environ = func() []string {
			return []string{"PATH=/usr/bin:/bin", "MULTICA_TOKEN=leak", "MULTICA_SERVER_URL=https://inherited.example", "MULTICA_WORKSPACE=env-default"}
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
	setConfirmed := func(value string) {
		t.Helper()
		snapshot, err := srv.runtime.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		saved := snapshot.Connections.Multica.Saved
		if saved == nil {
			t.Fatal("missing saved record")
		}
		if err := srv.runtime.store.Update(func(st *State) error {
			st.Runtime.Workspace = &WorkspaceSelection{
				Value: value, Mode: ConnectionModeTakeover, Target: saved.Target,
				Profile: "main", CredentialVersion: saved.CredentialVersion,
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	reset := func() {
		_ = os.Remove(switchLog)
		_ = srv.runtime.store.Update(func(st *State) error { st.Runtime.Workspace = nil; st.Runtime.DefaultWorkspace = ""; return nil })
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
	// specified available (Web-confirmed binding).
	reset()
	writeList(`{"workspaces":[{"id":"w1","slug":"alpha"},{"id":"w2","slug":"beta"}]}`)
	setConfirmed("alpha")
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	if res.Failure != nil {
		t.Fatalf("specified available: %+v", res)
	}
	raw, _ := os.ReadFile(switchLog)
	if strings.TrimSpace(string(raw)) != "alpha|"+target.String() {
		t.Fatalf("specified switch log = %q", raw)
	}
	if ws := srv.runtime.workspaceView(); ws.Specified != "alpha" {
		t.Fatalf("specified state = %+v", ws)
	}
	// specified unavailable -> hint and reselect.
	reset()
	writeList(`{"workspaces":[{"id":"w1","slug":"alpha"}]}`)
	setConfirmed("missing")
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	ws := srv.runtime.workspaceView()
	if res.Failure != nil || !res.NeedsReselect || !ws.SpecifiedUnavailable || !strings.Contains(ws.Message, "指定的工作区不可用") {
		t.Fatalf("specified unavailable result=%+v state=%+v", res, ws)
	}
	// one workspace auto selected, but never recorded as specified.
	reset()
	writeList(`{"workspaces":[{"id":"only","slug":"only"}]}`)
	before, _ := srv.runtime.store.Snapshot()
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	snapshot, _ := srv.runtime.store.Snapshot()
	if res.Failure != nil || snapshot.Runtime.Workspace != nil || snapshot.Revision != before.Revision || !strings.Contains(res.Message, "自动选择") {
		t.Fatalf("single auto result=%+v selection=%+v revision=%d/%d", res, snapshot.Runtime.Workspace, before.Revision, snapshot.Revision)
	}
	ws = srv.runtime.workspaceView()
	if ws.Specified != "" || ws.AutoSelected != "only" {
		t.Fatalf("single auto workspace state = %+v", ws)
	}
	raw, _ = os.ReadFile(switchLog)
	if strings.TrimSpace(string(raw)) != "only|"+target.String() {
		t.Fatalf("auto switch log = %q", raw)
	}
	view := srv.runtime.pageView()
	if view.DefaultWorkspace != "" || view.Workspaces.Specified != "" || view.Workspaces.Current != "only" || view.Workspaces.AutoSelected != "only" {
		t.Fatalf("auto page view default=%q workspaces=%+v", view.DefaultWorkspace, view.Workspaces)
	}
	// multiple workspaces leave default unset; MULTICA_WORKSPACE is ignored.
	reset()
	writeList(`{"workspaces":[{"id":"w1","slug":"alpha"},{"id":"w2","slug":"beta"}]}`)
	res = srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	snapshot, _ = srv.runtime.store.Snapshot()
	if res.Failure != nil || snapshot.Runtime.Workspace != nil || !strings.Contains(res.Message, "存在多个工作区") {
		t.Fatalf("multiple result=%+v selection=%+v", res, snapshot.Runtime.Workspace)
	}
	view = srv.runtime.pageView()
	if view.DefaultWorkspace != "" || view.Workspaces.Specified != "" {
		t.Fatalf("takeover fell back to MULTICA_WORKSPACE: default=%q workspaces=%+v", view.DefaultWorkspace, view.Workspaces)
	}
	if _, err := os.Stat(switchLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("switch invoked for multiple workspaces without selection")
	}
	// manual change preview old/new then persist bound selection.
	preview, err := srv.runtime.previewWorkspaceChange("beta")
	if err != nil || preview.Old != "" || preview.New != "beta" || !preview.Changed {
		t.Fatalf("manual preview = %+v err=%v", preview, err)
	}
	if err := srv.runtime.changeWorkspace("beta"); err != nil {
		t.Fatalf("manual change: %v", err)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	saved := snapshot.Connections.Multica.Saved
	selection := snapshot.Runtime.Workspace
	if selection == nil || selection.Value != "beta" || selection.Mode != ConnectionModeTakeover ||
		selection.Target != saved.Target || selection.Profile != "main" ||
		selection.CredentialVersion != saved.CredentialVersion || selection.ConfirmedAt == "" {
		t.Fatalf("manual selection = %+v saved=%+v", selection, saved)
	}
	view = srv.runtime.pageView()
	if view.DefaultWorkspace != "beta" || view.Workspaces.Specified != "beta" || view.Workspaces.Current != "beta" {
		t.Fatalf("manual page view default=%q workspaces=%+v", view.DefaultWorkspace, view.Workspaces)
	}
	if _, err := srv.runtime.previewWorkspaceChange("unknown"); err == nil {
		t.Fatal("preview accepted workspace outside queried list")
	}
}

func TestParseWorkspaceListAcceptsOnlyTopLevelArrayOrSingleWrappedArray(t *testing.T) {
	valid := []struct {
		name  string
		raw   string
		value []string
	}{
		{name: "top level array", raw: `[{"id":"w1","slug":"alpha","name":"Alpha"},{"id":"w2"}]`, value: []string{"alpha", "w2"}},
		{name: "wrapped array", raw: `{"workspaces":[{"id":"w1","slug":"alpha"},{"slug":"beta"}]}`, value: []string{"alpha", "beta"}},
		{name: "wrapped other key", raw: `{"items":[{"id":"w1"}]}`, value: []string{"w1"}},
		{name: "empty top level array", raw: `[]`, value: nil},
		{name: "empty wrapped array", raw: `{"workspaces":[]}`, value: nil},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			options, err := parseWorkspaceList([]byte(tc.raw))
			if err != nil {
				t.Fatalf("parse valid list: %v", err)
			}
			if len(options) != len(tc.value) {
				t.Fatalf("options = %+v, want values %v", options, tc.value)
			}
			for i, value := range tc.value {
				if options[i].Value != value {
					t.Fatalf("option %d = %+v, want value %q", i, options[i], value)
				}
			}
		})
	}
	invalid := []struct {
		name string
		raw  string
	}{
		{name: "null", raw: `null`},
		{name: "number", raw: `123`},
		{name: "string", raw: `"alpha"`},
		{name: "boolean", raw: `true`},
		{name: "object without array", raw: `{}`},
		{name: "object with null", raw: `{"workspaces":null}`},
		{name: "object with number", raw: `{"workspaces":123}`},
		{name: "object with multiple keys", raw: `{"workspaces":[],"extra":1}`},
		{name: "two arrays", raw: `{"a":[],"b":[]}`},
		{name: "nested array", raw: `{"workspaces":{"items":[]}}`},
		{name: "null element", raw: `{"workspaces":[null]}`},
		{name: "number element", raw: `[123]`},
		{name: "string element", raw: `["alpha"]`},
		{name: "array element", raw: `{"workspaces":[[]]}`},
		{name: "missing id slug", raw: `{"workspaces":[{"name":"only"}]}`},
		{name: "numeric id only", raw: `{"workspaces":[{"id":123}]}`},
		{name: "empty id and slug", raw: `{"workspaces":[{"id":"","slug":""}]}`},
		{name: "whitespace id only", raw: `{"workspaces":[{"id":"   "}]}`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if options, err := parseWorkspaceList([]byte(tc.raw)); err == nil {
				t.Fatalf("parse invalid list accepted: %+v", options)
			}
		})
	}
}

func TestWorkspaceSelectionSurvivesBlankPATSaveAndPendingTargetBranchKeepsFullSnapshot(t *testing.T) {
	srv, env := startBEnv(t, nil)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-one")
	snapshot, _ := srv.runtime.store.Snapshot()
	beforeSaved := copyConnectionRecord(snapshot.Connections.Multica.Saved)
	if beforeSaved == nil {
		t.Fatal("missing saved record")
	}
	if err := srv.runtime.store.Update(func(st *State) error {
		st.Runtime.Workspace = &WorkspaceSelection{
			Value: "beta", Mode: ConnectionModeTakeover, Target: beforeSaved.Target,
			Profile: "main", CredentialVersion: beforeSaved.CredentialVersion,
			ConfirmedAt: "2026-12-23T08:30:00Z",
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(time.Minute)
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: ""}); err != nil {
		t.Fatalf("blank PAT save: %v", err)
	}
	after, _ := srv.runtime.store.Snapshot()
	if after.Runtime.Workspace == nil || after.Runtime.Workspace.Value != "beta" {
		t.Fatalf("blank PAT same-address save cleared confirmed workspace: %+v", after.Runtime.Workspace)
	}
	if after.Connections.Multica.Saved == nil || after.Connections.Multica.Saved.RecordedAt == beforeSaved.RecordedAt {
		t.Fatalf("fixture did not refresh RecordedAt: before=%+v after=%+v", beforeSaved, after.Connections.Multica.Saved)
	}
	if got := confirmedWorkspaceSelection(after, ConnectionModeTakeover, target, "main", beforeSaved.CredentialVersion); got != "beta" {
		t.Fatalf("confirmed workspace after blank PAT save = %q, want beta", got)
	}

	binding := ServiceConnectionState{
		Mode:  ConnectionModeTakeover,
		Saved: &ConnectionRecord{Target: target, Profile: "main", CredentialField: "pat", CredentialVersion: 3, RecordedAt: "2026-12-23T08:30:00Z"},
	}
	ignoredTime := *binding.Saved
	ignoredTime.RecordedAt = "2026-12-23T09:00:00Z"
	if !serviceConnectionBindingEqual(binding, ServiceConnectionState{Mode: binding.Mode, Saved: &ignoredTime}) {
		t.Fatal("workspace binding compared RecordedAt")
	}
	otherTarget, _ := ParseCredentialTarget("https://other.example")
	changes := []struct {
		name    string
		mutated ServiceConnectionState
	}{
		{name: "mode", mutated: ServiceConnectionState{Mode: ConnectionModeInherited, Saved: &ignoredTime}},
		{name: "target", mutated: ServiceConnectionState{Mode: binding.Mode, Saved: &ConnectionRecord{Target: otherTarget, Profile: "main", CredentialField: "pat", CredentialVersion: 3}}},
		{name: "profile", mutated: ServiceConnectionState{Mode: binding.Mode, Saved: &ConnectionRecord{Target: target, Profile: "other", CredentialField: "pat", CredentialVersion: 3}}},
		{name: "credential field", mutated: ServiceConnectionState{Mode: binding.Mode, Saved: &ConnectionRecord{Target: target, Profile: "main", CredentialField: "other", CredentialVersion: 3}}},
		{name: "credential version", mutated: ServiceConnectionState{Mode: binding.Mode, Saved: &ConnectionRecord{Target: target, Profile: "main", CredentialField: "pat", CredentialVersion: 4}}},
	}
	for _, tc := range changes {
		if serviceConnectionBindingEqual(binding, tc.mutated) {
			t.Fatalf("workspace binding ignored %s change", tc.name)
		}
	}

	// The target-revision pending branch still requires the complete snapshot
	// equality, including RecordedAt.
	paths := RuntimeContractForHome(env.cfg.Home)
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: after.Revision - 1, TargetRevision: after.Revision,
		Mode: ConnectionModeTakeover,
		Snapshot: ServiceConnectionState{
			Mode: ConnectionModeTakeover, Saved: copyConnectionRecord(after.Connections.Multica.Saved),
		},
	}
	pending.Snapshot.Saved.RecordedAt = "2026-12-23T09:30:00Z"
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.runtime.verifyPendingLocked(pending); !errors.Is(err, ErrRuntimeStateMismatch) {
		t.Fatalf("target revision snapshot with different RecordedAt err = %v, want ErrRuntimeStateMismatch", err)
	}
}

func TestWorkspaceSelectionInvalidatesOnTargetProfileModeOrCredentialVersion(t *testing.T) {
	listPath := filepath.Join(t.TempDir(), "workspaces.json")
	switchLog := filepath.Join(t.TempDir(), "switch.log")
	script := filepath.Join(t.TempDir(), "fake-ws-multica")
	body := "#!/bin/sh\n" +
		"if [ \"$3\" = \"workspace\" ] && [ \"$4\" = \"list\" ]; then cat " + listPath + "; exit 0; fi\n" +
		"if [ \"$3\" = \"workspace\" ] && [ \"$4\" = \"switch\" ]; then echo \"$5\" >> " + switchLog + "; exit 0; fi\n" +
		"exit 1\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(listPath, []byte(`{"workspaces":[{"id":"w1","slug":"alpha"},{"id":"w2","slug":"beta"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, env := startBEnv(t, func(env *testEnv) {
		env.cfg.MulticaCLI = script
		env.cfg.DefaultWorkspace = "env-default"
	})
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-one")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	writeProfile := func(pat string) {
		t.Helper()
		_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
		if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":%q,"server_url":%q}`, pat, target.String())), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeProfile("pat-one")
	snapshot, _ := srv.runtime.store.Snapshot()
	saved := snapshot.Connections.Multica.Saved
	base := WorkspaceSelection{
		Value: "beta", Mode: ConnectionModeTakeover, Target: saved.Target,
		Profile: "main", CredentialVersion: saved.CredentialVersion,
	}
	queryNoSwitch := func(t *testing.T) {
		t.Helper()
		srv.runtime.setWorkspaceState(workspaceState{})
		_ = os.Remove(switchLog)
		res := srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
		if res.Failure != nil || !strings.Contains(res.Message, "存在多个工作区") {
			t.Fatalf("stale selection result = %+v", res)
		}
		if _, err := os.Stat(switchLog); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale selection invoked switch: %s", mustReadFileString(t, switchLog))
		}
		if ws := srv.runtime.workspaceView(); ws.Specified != "" {
			t.Fatalf("stale selection treated as specified: %+v", ws)
		}
		if view := srv.runtime.pageView(); view.DefaultWorkspace != "" {
			t.Fatalf("stale selection shown as default: %q", view.DefaultWorkspace)
		}
		if snap, err := srv.runtime.store.Snapshot(); err != nil || snap.Runtime.DefaultWorkspace != "" {
			t.Fatalf("legacy default_workspace survived parse: %q err=%v", snap.Runtime.DefaultWorkspace, err)
		}
	}
	storeSelection := func(selection *WorkspaceSelection, legacy string) {
		t.Helper()
		if err := srv.runtime.store.Update(func(st *State) error {
			st.Runtime.Workspace = selection
			st.Runtime.DefaultWorkspace = legacy
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	// Legacy unbound default_workspace is ignored, including after re-save.
	storeSelection(nil, "beta")
	queryNoSwitch(t)
	// Wrong target.
	wrongTarget := base
	wrongTarget.Target, _ = ParseCredentialTarget("https://other.example")
	storeSelection(&wrongTarget, "")
	queryNoSwitch(t)
	// Wrong profile.
	wrongProfile := base
	wrongProfile.Profile = "work"
	storeSelection(&wrongProfile, "")
	queryNoSwitch(t)
	// Wrong credential version.
	wrongVersion := base
	wrongVersion.CredentialVersion = saved.CredentialVersion + 100
	storeSelection(&wrongVersion, "")
	queryNoSwitch(t)
	// Wrong mode.
	wrongMode := base
	wrongMode.Mode = ConnectionModeInherited
	wrongMode.CredentialVersion = 0
	storeSelection(&wrongMode, "")
	queryNoSwitch(t)
	// Matching binding is applied.
	storeSelection(&base, "")
	srv.runtime.setWorkspaceState(workspaceState{})
	res := srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	if res.Failure != nil || strings.TrimSpace(mustReadFileString(t, switchLog)) != "beta" {
		t.Fatalf("matching selection result=%+v log=%q", res, mustReadFileString(t, switchLog))
	}
	// Saving a new account clears the old selection and never reuses it.
	saveTestConnection(t, srv, target.String(), "pat-two")
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.Runtime.Workspace != nil {
		t.Fatalf("connection change kept old workspace selection: %+v", snapshot.Runtime.Workspace)
	}
	writeProfile("pat-two")
	queryNoSwitch(t)
}

func TestWorkspaceDisabledRejectsQueryAndSwitchWithConflict(t *testing.T) {
	cliLog := filepath.Join(t.TempDir(), "cli.log")
	script := filepath.Join(t.TempDir(), "fake-multica")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho invoked >> "+cliLog+"\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.MulticaCLI = script
	})
	if err := srv.runtime.store.Update(func(st *State) error {
		st.Connections.Multica = ServiceConnectionState{Mode: ConnectionModeDisabled}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	session, csrf := newBAPISession(t, srv)
	for _, call := range []struct {
		path string
		body any
	}{
		{"/api/multica/workspaces/query", map[string]any{}},
		{"/api/multica/workspaces/preview", map[string]any{"workspace": "alpha"}},
		{"/api/multica/workspaces/change", map[string]any{"workspace": "alpha"}},
	} {
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, call.path, call.body)
		if code != http.StatusConflict {
			t.Fatalf("%s status=%d body=%v, want 409", call.path, code, payload)
		}
		message, _ := payload["error"].(string)
		if !strings.Contains(message, "已停用") {
			t.Fatalf("%s error=%q, want disabled reason", call.path, message)
		}
	}
	if _, err := os.Stat(cliLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("disabled mode invoked the CLI")
	}
	if _, err := srv.runtime.previewWorkspaceChange("alpha"); !errors.Is(err, ErrWorkspaceDisabled) {
		t.Fatalf("preview in disabled mode err=%v, want ErrWorkspaceDisabled", err)
	}
	if err := srv.runtime.changeWorkspace("alpha"); !errors.Is(err, ErrWorkspaceDisabled) {
		t.Fatalf("change in disabled mode err=%v, want ErrWorkspaceDisabled", err)
	}
	res := srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
	if !res.Disabled || res.Failure == nil || !strings.Contains(res.Message, "已停用") {
		t.Fatalf("query in disabled mode result=%+v", res)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Runtime.Workspace != nil {
		t.Fatalf("disabled mode wrote a selection: %+v", snapshot.Runtime.Workspace)
	}
}

func TestInheritedDeployerTargetApprovedWithoutAllowlistButLoopbackHTTPSRequired(t *testing.T) {
	for _, raw := range []string{"https://10.0.0.5", "https://192.168.1.10:8443/base", "https://internal.example", "http://10.0.0.5", "http://internal.example:8080/base"} {
		if _, err := ValidateInheritedServerURL(raw); err != nil {
			t.Errorf("ValidateInheritedServerURL rejected deployer target %s: %v", raw, err)
		}
	}
	for _, raw := range []string{"http://127.0.0.1", "http://localhost", "https://127.0.0.1", "https://[::1]", "https://localhost", "https://0.0.0.0", "https://[::]"} {
		if _, err := ValidateInheritedServerURL(raw); err == nil {
			t.Errorf("ValidateInheritedServerURL accepted %s", raw)
		}
	}
	target, err := ParseCredentialTarget("https://10.0.0.5")
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{ResolveHostIP: func(string) ([]string, error) { return []string{"10.0.0.5"}, nil }}
	if failure := checkTargetBeforeLogin(cfg, ConnectionModeInherited, target); failure != nil {
		t.Fatalf("inherited deployer target rejected without allowlist: %+v", failure)
	}
	if failure := checkTargetBeforeLogin(cfg, ConnectionModeTakeover, target); failure == nil || failure.Class != FailureTargetNotApproved {
		t.Fatalf("takeover private target without allowlist = %+v, want %s", failure, FailureTargetNotApproved)
	}
	// DNS resolution to a non-public address is approved for inherited, but a
	// loopback resolution result is rejected in both modes.
	dnsTarget, _ := ParseCredentialTarget("https://internal.example")
	cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"10.2.3.4"}, nil }
	if _, class, err := resolveMulticaTargetForMode(cfg, ConnectionModeInherited, dnsTarget); err != nil {
		t.Fatalf("inherited private DNS rejected: class=%s err=%v", class, err)
	}
	if _, class, err := resolveMulticaTargetForMode(cfg, ConnectionModeTakeover, dnsTarget); err == nil || class != FailureTargetNotApproved {
		t.Fatalf("takeover private DNS class=%q err=%v", class, err)
	}
	cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"127.0.0.1"}, nil }
	if failure := checkTargetBeforeLogin(cfg, ConnectionModeInherited, dnsTarget); failure == nil || failure.Class != FailureTargetNotApproved {
		t.Fatalf("inherited loopback resolution = %+v, want rejected", failure)
	}
	// The inherited login egress proxy accepts the approved private target and
	// still dials the resolved address behind the proxy.
	cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"10.0.0.5"}, nil }
	var peer net.Conn
	var peerMu sync.Mutex
	cfg.DialProxy = func(context.Context, string, string) (net.Conn, error) {
		server, client := net.Pipe()
		peerMu.Lock()
		peer = client
		peerMu.Unlock()
		return server, nil
	}
	proxy, err := startLoginEgressProxyWithContext(context.Background(), cfg, ConnectionModeInherited, target)
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	conn, err := net.DialTimeout("tcp", strings.TrimPrefix(proxy.URL(), "http://"), 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	_, _ = io.WriteString(conn, "CONNECT 10.0.0.5:443 HTTP/1.1\r\nHost: 10.0.0.5:443\r\n\r\n")
	line, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(line, "200") || !proxy.HadTunnel() {
		t.Fatalf("inherited private proxy reply=%q tunnel=%v class=%q", line, proxy.HadTunnel(), proxy.RejectClass())
	}
	_ = conn.Close()
	peerMu.Lock()
	if peer != nil {
		_ = peer.Close()
	}
	peerMu.Unlock()
}

func TestWorkspaceQueryClassificationExitOneAndInvalidList(t *testing.T) {
	cases := []struct {
		name     string
		script   string
		want     string
		reason   string
		nextStep string
	}{
		{
			name:     "no server configured",
			script:   `echo "No server configured. Run 'multica setup' first." >&2; exit 1`,
			want:     FailureUnknown,
			reason:   "CLI 未配置服务地址。",
			nextStep: "请检查服务地址与 profile 配置。",
		},
		{
			name:   "generic markerless exit one",
			script: `echo "synthetic-local-error-marker" >&2; exit 1`,
			want:   FailureUnknown,
			reason: "命令未完成，未获得可识别的服务端响应。",
		},
		{
			name:     "go decode number list",
			script:   `printf '%s\n' 'list workspaces: json: cannot unmarshal number into Go value of type []main.workspaceSummary' '' '[debug] list workspaces: json: cannot unmarshal number into Go value of type []main.workspaceSummary' >&2; exit 1`,
			want:     FailureServerError,
			reason:   "目标服务返回了服务端错误或无效响应。",
			nextStep: "请稍后重试。",
		},
		{
			name:     "go decode object without array",
			script:   `printf '%s\n' 'list workspaces: json: cannot unmarshal object into Go value of type []main.workspaceSummary' '' '[debug] list workspaces: json: cannot unmarshal object into Go value of type []main.workspaceSummary' >&2; exit 1`,
			want:     FailureServerError,
			reason:   "目标服务返回了服务端错误或无效响应。",
			nextStep: "请稍后重试。",
		},
		{
			name:     "rate limited 429",
			script:   `printf '%s\n' 'too many requests' '' '[debug] list workspaces: GET /api/workspaces returned 429: {"error": "too many requests"}' '[debug] http: GET /api/workspaces status=429 body={"error": "too many requests"}' >&2; exit 1`,
			want:     FailureServerError,
			reason:   "目标服务返回了服务端错误或无效响应。",
			nextStep: "请稍后重试。",
		},
		{
			name:   "exit zero unparsable list",
			script: `echo "synthetic-invalid-json-marker"; exit 0`,
			want:   FailureServerError,
			reason: "服务端返回了无效的工作区列表。",
		},
		{
			name:   "null list",
			script: `echo "null"; exit 0`,
			want:   FailureServerError,
			reason: "服务端返回了无效的工作区列表。",
		},
		{
			name:   "number list",
			script: `echo "123"; exit 0`,
			want:   FailureServerError,
			reason: "服务端返回了无效的工作区列表。",
		},
		{
			name:   "object without array",
			script: `echo '{"workspaces":"none"}'; exit 0`,
			want:   FailureServerError,
			reason: "服务端返回了无效的工作区列表。",
		},
		{
			name:   "non workspace element",
			script: `echo '{"workspaces":[{"name":"missing-id-or-slug"}]}'; exit 0`,
			want:   FailureServerError,
			reason: "服务端返回了无效的工作区列表。",
		},
		{
			name:   "null workspace element",
			script: `echo '{"workspaces":[null]}'; exit 0`,
			want:   FailureServerError,
			reason: "服务端返回了无效的工作区列表。",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, env := startBEnv(t, func(env *testEnv) {
				env.cfg.MulticaCLI = filepath.Join(env.dir, "fake-multica")
				writeFakeMultica(t, env.cfg.MulticaCLI, tc.script)
			})
			target, _ := ParseCredentialTarget("https://example.test")
			saveTestConnection(t, srv, target.String(), "pat-ws")
			profilePath, _ := profileConfigPath(env.cfg.Home, "main")
			_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
			if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":"pat-ws","server_url":%q}`, target.String())), 0o600); err != nil {
				t.Fatal(err)
			}
			res := srv.runtime.queryAndSelectWorkspacesLocked(true, nil)
			if res.Failure == nil {
				t.Fatalf("result = %+v, want failure", res)
			}
			if res.Failure.Class != tc.want || res.Failure.Reason != tc.reason {
				t.Fatalf("failure = %+v, want class=%q reason=%q", res.Failure, tc.want, tc.reason)
			}
			if tc.nextStep != "" && res.Failure.NextStep != tc.nextStep {
				t.Fatalf("next step = %q, want %q", res.Failure.NextStep, tc.nextStep)
			}
			payload, _ := json.Marshal(res)
			if strings.Contains(string(payload), "synthetic-") {
				t.Fatalf("failure leaked raw CLI output: %s", payload)
			}
			// Login classification keeps its measured fallback unchanged.
			loginInfo := classifyCLIError(errors.New("exit status 1"), []byte("No server configured. Run 'multica setup' first."), nil, false)
			if loginInfo.Class != FailureServerError {
				t.Fatalf("login fallback changed: %+v", loginInfo)
			}
		})
	}
	queryInfo := classifyCLIQueryError(errors.New("exit status 1"), []byte("No server configured. Run 'multica setup' first."), nil, false)
	if queryInfo.Class != FailureUnknown || queryInfo.Reason != "CLI 未配置服务地址。" || queryInfo.NextStep != "请检查服务地址与 profile 配置。" {
		t.Fatalf("query classifier fixed sentence = %+v", queryInfo)
	}
	queryInfo = classifyCLIQueryError(errors.New("exit status 1"), []byte("synthetic local failure"), nil, false)
	if queryInfo.Class != FailureUnknown || queryInfo.Reason != "命令未完成，未获得可识别的服务端响应。" {
		t.Fatalf("query classifier markerless exit 1 = %+v", queryInfo)
	}
	// Workspace switch shares the query fallback (exit 1 without a marker is
	// not a server error), while exit 3 remains credential rejection.
	srv, env := startBEnv(t, func(env *testEnv) {
		writeFakeMultica(t, filepath.Join(env.dir, "fake-multica"), `echo "synthetic switch local error" >&2; exit 1`)
	})
	target, _ := ParseCredentialTarget("https://example.test")
	failure := srv.runtime.switchWorkspaceCLI(ConnectionModeTakeover, target, "alpha")
	if failure == nil || failure.Class != FailureUnknown || failure.Reason != "命令未完成，未获得可识别的服务端响应。" {
		t.Fatalf("switch markerless exit 1 = %+v", failure)
	}
	writeFakeMultica(t, env.cfg.MulticaCLI, `printf '%s\n' 'list workspaces: json: cannot unmarshal number into Go value of type []main.workspaceSummary' '' '[debug] list workspaces: json: cannot unmarshal number into Go value of type []main.workspaceSummary' >&2; exit 1`)
	failure = srv.runtime.switchWorkspaceCLI(ConnectionModeTakeover, target, "alpha")
	if failure == nil || failure.Class != FailureServerError || failure.NextStep != "请稍后重试。" {
		t.Fatalf("switch go decode failure = %+v", failure)
	}
	writeFakeMultica(t, env.cfg.MulticaCLI, `echo "synthetic switch credential error" >&2; exit 3`)
	failure = srv.runtime.switchWorkspaceCLI(ConnectionModeTakeover, target, "alpha")
	if failure == nil || failure.Class != FailureCredentialRejected {
		t.Fatalf("switch exit 3 = %+v", failure)
	}
}

func mustReadFileString(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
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

func TestLoginEnvironmentForcesDebugForLoginAndWorkspaceButNotDaemon(t *testing.T) {
	env := newTestEnv(t)
	cfg := env.cfg.withDefaults()
	cfg.Environ = func() []string {
		return []string{"PATH=/bin", "MULTICA_DEBUG=0", "MULTICA_TOKEN=secret", "MULTICA_TOKEN_FILE=/x", "MULTICA_SERVER_URL=https://evil", "MULTICA_WORKSPACE_ID=ws-override", "HOME=/root"}
	}
	countDebug := func(entries []string) int {
		n := 0
		for _, entry := range entries {
			if strings.HasPrefix(entry, "MULTICA_DEBUG=") {
				n++
				if entry != "MULTICA_DEBUG=1" {
					t.Fatalf("unexpected debug entry: %q", entry)
				}
			}
		}
		return n
	}
	loginEnv := sanitizedLoginEnvironment(cfg, "/tmp/isolated")
	joined := strings.Join(loginEnv, "\n")
	if strings.Contains(joined, "MULTICA_TOKEN") || strings.Contains(joined, "MULTICA_SERVER_URL") || strings.Contains(joined, "MULTICA_WORKSPACE_ID") {
		t.Fatalf("login env retained forbidden variables: %v", loginEnv)
	}
	if countDebug(loginEnv) != 1 {
		t.Fatalf("login env must contain exactly one MULTICA_DEBUG=1: %v", loginEnv)
	}
	target := CredentialTarget{Scheme: "https", Host: "example.test", Port: 443, PathPrefix: "/"}
	for _, mode := range []string{ConnectionModeTakeover, ConnectionModeInherited} {
		ws := workspaceCLIEnv(cfg, mode, target)
		wsJoined := strings.Join(ws, "\n")
		if countDebug(ws) != 1 {
			t.Fatalf("%s workspace env must contain exactly one MULTICA_DEBUG=1: %v", mode, ws)
		}
		if mode == ConnectionModeTakeover {
			if strings.Contains(wsJoined, "MULTICA_WORKSPACE_ID") || strings.Contains(wsJoined, "MULTICA_TOKEN=secret") {
				t.Fatalf("%s workspace env retained forbidden variables: %v", mode, ws)
			}
		} else if !strings.Contains(wsJoined, "MULTICA_SERVER_URL=https://evil") {
			t.Fatalf("inherited workspace env changed: %v", ws)
		}
	}
	for _, mode := range []string{ConnectionModeTakeover, ConnectionModeInherited, ConnectionModeDisabled} {
		daemon := daemonEnvironment(cfg, mode, target)
		if strings.Contains(strings.Join(daemon, "\n"), "MULTICA_DEBUG") {
			t.Fatalf("%s daemon env retained MULTICA_DEBUG: %v", mode, daemon)
		}
		if countDebug(daemon) != 0 {
			t.Fatalf("%s daemon env has debug: %v", mode, daemon)
		}
		if mode == ConnectionModeTakeover && strings.Contains(strings.Join(daemon, "\n"), "MULTICA_WORKSPACE_ID") {
			t.Fatalf("%s daemon env retained MULTICA_WORKSPACE_ID: %v", mode, daemon)
		}
	}
}

func TestListenerClosedStartupDoesNotRegisterOrRewriteExistingSnapshot(t *testing.T) {
	env := newTestEnv(t)
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	env.cfg.PATSecretFile = filepath.Join(env.dir, "absent-pat")
	if err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Start(); err != nil {
		t.Fatal(err)
	}
	beforeBytes, err := os.ReadFile(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	beforeSnapshot, err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	oldTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chtimes(env.cfg.StateFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(3 * time.Hour)
	if err := os.Remove(env.cfg.CertFile); err != nil {
		t.Fatal(err)
	}
	_, runtime, stateErr := newRuntimeCore(env.cfg, false)
	if stateErr != nil {
		t.Fatalf("unregistered startup stateErr: %v", stateErr)
	}
	defer runtime.close()
	afterBytes, err := os.ReadFile(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatal("listener-closed startup rewrote existing snapshot bytes")
	}
	afterInfo, err := os.Stat(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if !afterInfo.ModTime().Equal(oldTime) {
		t.Fatalf("listener-closed startup changed snapshot mtime: %v != %v", afterInfo.ModTime(), oldTime)
	}
	afterSnapshot, _ := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Snapshot()
	if afterSnapshot.Revision != beforeSnapshot.Revision || afterSnapshot.Runtime.LastStartedAt != beforeSnapshot.Runtime.LastStartedAt || afterSnapshot.UpdatedAt != beforeSnapshot.UpdatedAt {
		t.Fatalf("listener-closed startup registered activity: before=%+v after=%+v", beforeSnapshot.Runtime, afterSnapshot.Runtime)
	}
	if !strings.Contains(env.stderr.String(), "not registered") {
		t.Fatalf("missing unregistered startup log: %s", env.stderr.String())
	}
}

func TestListenerClosedStartupCreatesMissingSnapshotAndRecoversPending(t *testing.T) {
	t.Run("missing snapshot created", func(t *testing.T) {
		env := newTestEnv(t)
		if err := os.Remove(env.cfg.CertFile); err != nil {
			t.Fatal(err)
		}
		_, runtime, stateErr := newRuntimeCore(env.cfg, false)
		if stateErr != nil {
			t.Fatalf("stateErr: %v", stateErr)
		}
		defer runtime.close()
		snapshot, err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Snapshot()
		if err != nil {
			t.Fatalf("snapshot: %v", err)
		}
		if snapshot.Revision != 1 || snapshot.Connections.Multica.Mode != ConnectionModeInherited {
			t.Fatalf("created snapshot = %+v", snapshot)
		}
	})
	t.Run("pending recovered", func(t *testing.T) {
		env := newTestEnv(t)
		env.cfg.MulticaCLI = filepath.Join(env.dir, "fake-multica")
		writeFakeMultica(t, env.cfg.MulticaCLI, "ok")
		if err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now).Start(); err != nil {
			t.Fatal(err)
		}
		store := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.clock.Now)
		target, err := ParseCredentialTarget("https://example.test")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.PutCredential(ServiceMultica, "pat", target, 1, []byte("pat-pending")); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := store.Snapshot()
		record := &ConnectionRecord{Target: target, Profile: "main", CredentialField: "pat", CredentialVersion: 1}
		paths := RuntimeContractForHome(env.cfg.Home)
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode: ConnectionModeTakeover, Snapshot: ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: record},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		profilePath, _ := profileConfigPath(env.cfg.Home, NormalizeRuntimeProfile(env.cfg.Profile))
		if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(profilePath, []byte(`{"token":"pat-pending","server_url":"https://example.test"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cleanupDigest := profileCleanupDigest("pat-pending", target)
		if err := WriteRuntimeProfileCleanup(paths.Cleanup, RuntimeProfileCleanup{
			Version: 1, Service: ServiceMultica, Profile: "main", TokenDigest: cleanupDigest,
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(env.cfg.CertFile); err != nil {
			t.Fatal(err)
		}
		_, runtime, stateErr := newRuntimeCore(env.cfg, false)
		if stateErr != nil {
			t.Fatalf("stateErr: %v", stateErr)
		}
		defer runtime.close()
		if runtime.recoveryErr() != nil {
			t.Fatalf("recovery: %v", runtime.recoveryErr())
		}
		if _, exists, err := LoadRuntimeModePending(paths.Pending); err != nil || exists {
			t.Fatalf("pending remains: exists=%v err=%v", exists, err)
		}
		marker, exists, err := LoadTakeoverMarker(paths.Marker)
		if err != nil || !exists {
			t.Fatalf("marker missing: %v", err)
		}
		if mode, err := RuntimeServiceMode(marker, exists, ServiceMultica); err != nil || mode != RuntimeModeTakeover {
			t.Fatalf("marker mode=%q err=%v", mode, err)
		}
		after, _ := store.Snapshot()
		if after.Revision < pending.TargetRevision || after.Connections.Multica.Mode != ConnectionModeTakeover {
			t.Fatalf("pending not applied: %+v", after.Connections.Multica)
		}
		if _, exists, loadErr := LoadRuntimeProfileCleanup(paths.Cleanup); loadErr != nil || exists {
			t.Fatalf("residual cleanup remained exists=%v err=%v", exists, loadErr)
		}
		raw, _ := os.ReadFile(profilePath)
		if !strings.Contains(string(raw), "pat-pending") {
			t.Fatalf("residual cleanup unexpectedly changed profile: %s", raw)
		}
	})
}

func TestClassifyCLIErrorExtractsOnlyDebugMarkersAndFallsBack(t *testing.T) {
	deadline := context.DeadlineExceeded
	cases := []struct {
		name     string
		err      error
		stderr   string
		ctxErr   error
		noCLI    bool
		want     string
		nextStep string
	}{
		{name: "401 marker", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/me status=401 body=SECRET-BODY", want: FailureCredentialRejected},
		{name: "403 marker", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/me status=403 body=SECRET-BODY", want: FailureForbidden},
		{name: "500 marker", err: errors.New("exit status 1"), stderr: "[debug] http: GET /api/me status=500 body=SECRET-BODY", want: FailureServerError, nextStep: "请稍后重试。"},
		{name: "400 marker ignores exit 3", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/me status=400 body=SECRET-BODY", want: FailureServerError, nextStep: "请稍后重试。"},
		{name: "429 marker ignores exit 3", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/workspaces status=429 body=SECRET-BODY", want: FailureServerError, nextStep: "请稍后重试。"},
		{name: "302 marker keeps exit fallback", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/workspaces status=302 body=SECRET-BODY", want: FailureCredentialRejected},
		{name: "2xx invalid json marker", err: errors.New("exit status 1"), stderr: "[debug] http: GET /api/me status=200 body=not-json", want: FailureServerError, nextStep: "请稍后重试。"},
		{name: "network tls marker", err: errors.New("exit status 2"), stderr: "[debug] network: op=\"GET /api/me\" kind=network_tls cause=SECRET-BODY", want: FailureNetwork},
		{name: "network refused marker", err: errors.New("exit status 2"), stderr: "[debug] network: op=\"GET /api/me\" kind=network_refused cause=SECRET-BODY", want: FailureNetwork},
		{name: "200 then 403 uses last non-2xx", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/me status=200\n[debug] http: GET /api/workspaces status=403 body=SECRET-BODY", want: FailureForbidden},
		{name: "403 then 200 stays forbidden", err: errors.New("exit status 3"), stderr: "[debug] http: GET /api/workspaces status=403\n[debug] http: GET /api/me status=200", want: FailureForbidden},
		{name: "200 then network refused", err: errors.New("exit status 2"), stderr: "[debug] http: GET /api/me status=200\n[debug] network: op=\"GET /api/workspaces\" kind=network_refused cause=SECRET-BODY", want: FailureNetwork},
		{name: "200 then 429 login falls back to server error", err: errors.New("exit status 1"), stderr: "[debug] http: GET /api/me status=200\n[debug] http: GET /api/workspaces status=429 body=SECRET-BODY", want: FailureServerError},
		{name: "200 then 429 then network marker", err: errors.New("exit status 1"), stderr: "[debug] http: GET /api/me status=200\n[debug] http: GET /api/workspaces status=429\n[debug] network: op=\"GET /api/me\" kind=network_refused cause=SECRET-BODY", want: FailureNetwork},
		{name: "429 then exit 2 tls sentence", err: errors.New("exit status 2"), stderr: "[debug] http: GET /api/workspaces status=429\nCould not establish a secure connection to the Multica server (TLS/certificate error).", want: FailureNetwork},
		{name: "network offline marker", err: errors.New("exit status 2"), stderr: "[debug] network: op=\"GET /api/me\" kind=network_offline cause=SECRET-BODY", want: FailureNetwork},
		{name: "exit 3 fallback", err: errors.New("exit status 3"), stderr: "Could not sign in", want: FailureCredentialRejected},
		{name: "exit 1 invalid json fallback", err: errors.New("exit status 1"), stderr: "[debug] me: invalid character 'n'", want: FailureServerError, nextStep: "请稍后重试。"},
		{name: "exit 2 tls sentence", err: errors.New("exit status 2"), stderr: "Could not establish a secure connection to the Multica server (TLS/certificate error). Check your system clock and CA certificates.", want: FailureNetwork},
		{name: "exit 2 connect sentence", err: errors.New("exit status 2"), stderr: "Could not connect to the Multica server. Make sure the server address is correct and reachable.", want: FailureNetwork},
		{name: "exit 2 reach sentence", err: errors.New("exit status 2"), stderr: "Could not reach the Multica server. Check your network connection.", want: FailureNetwork},
		{name: "not authenticated overrides exit 1", err: errors.New("exit status 1"), stderr: "not authenticated: run 'multica login' first", want: FailureCredentialRejected},
		{name: "timer timeout overrides marker", err: errors.New("signal: killed"), stderr: "[debug] http: GET /api/me status=500", ctxErr: deadline, want: FailureTimeout},
		{name: "cli unavailable", err: errors.New("boom"), noCLI: true, want: FailureCLI},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info := classifyCLIError(tc.err, []byte(tc.stderr), tc.ctxErr, tc.noCLI)
			if info.Class != tc.want {
				t.Fatalf("class = %q, want %q (info=%+v)", info.Class, tc.want, info)
			}
			if tc.nextStep != "" && info.NextStep != tc.nextStep {
				t.Fatalf("next step = %q, want %q", info.NextStep, tc.nextStep)
			}
			raw, _ := json.Marshal(info)
			if strings.Contains(string(raw), "SECRET-BODY") || strings.Contains(string(raw), "invalid character") {
				t.Fatalf("raw CLI output leaked into failure info: %s", raw)
			}
		})
	}
	queryInfo := classifyCLIQueryError(errors.New("exit status 1"), []byte("[debug] http: GET /api/me status=200\n[debug] http: GET /api/workspaces status=429 body=SECRET-BODY"), nil, false)
	if queryInfo.Class != FailureServerError || queryInfo.NextStep != "请稍后重试。" {
		t.Fatalf("query 200 then 429 = %+v, want server error", queryInfo)
	}
	if raw, _ := json.Marshal(queryInfo); strings.Contains(string(raw), "SECRET-BODY") {
		t.Fatalf("query 429 failure leaked raw CLI output: %s", raw)
	}
	queryInfo = classifyCLIQueryError(errors.New("exit status 1"), []byte("[debug] http: GET /api/me status=200\n[debug] http: GET /api/workspaces status=429\n[debug] network: op=\"GET /api/me\" kind=network_refused cause=SECRET-BODY"), nil, false)
	if queryInfo.Class != FailureNetwork {
		t.Fatalf("query 429 then network = %+v, want network", queryInfo)
	}
	queryInfo = classifyCLIQueryError(errors.New("exit status 1"), []byte("[debug] http: GET /api/workspaces status=302 body=SECRET-BODY"), nil, false)
	if queryInfo.Class != FailureUnknown || queryInfo.Reason != "命令未完成，未获得可识别的服务端响应。" {
		t.Fatalf("query 302 marker = %+v, want unknown unchanged", queryInfo)
	}
	for _, bodyText := range []string{
		"json: cannot unmarshal number into Go value of type []main.workspaceSummary",
		"invalid character 'n' looking for beginning of value",
		"unexpected end of json input",
	} {
		queryInfo = classifyCLIQueryError(errors.New("exit status 1"), []byte(`[debug] http: GET /api/workspaces status=302 body={"message":"`+bodyText+`"}`), nil, false)
		if queryInfo.Class != FailureUnknown || queryInfo.Reason != "命令未完成，未获得可识别的服务端响应。" {
			t.Fatalf("query 302 body %q = %+v, want unknown unchanged", bodyText, queryInfo)
		}
	}
	queryInfo = classifyCLIQueryError(errors.New("exit status 1"), []byte("[debug] http: GET /api/workspaces status=302 body={\"message\":\"json: cannot unmarshal number\"}\nlist workspaces: json: cannot unmarshal number into Go value of type []main.workspaceSummary"), nil, false)
	if queryInfo.Class != FailureServerError || queryInfo.Reason != "目标服务返回了服务端错误或无效响应。" {
		t.Fatalf("query 302 body followed by CLI decode diagnostic = %+v, want server error", queryInfo)
	}
}

func TestGoJSONDecodeFailureRequiresCLICommandPrefix(t *testing.T) {
	cases := []struct {
		name string
		line string
		want bool
	}{
		{
			name: "real list workspaces unmarshal sample",
			line: "list workspaces: json: cannot unmarshal number into Go value of type []main.workspaceSummary",
			want: true,
		},
		{
			name: "debug list workspaces unmarshal sample",
			line: "[debug] list workspaces: json: cannot unmarshal object into Go value of type []main.workspaceSummary",
			want: true,
		},
		{
			name: "list workspaces invalid character sample",
			line: "list workspaces: invalid character 'n' looking for beginning of value",
			want: true,
		},
		{
			name: "list workspaces unexpected end sample",
			line: "list workspaces: unexpected end of json input",
			want: true,
		},
		{
			name: "real debug me invalid character sample",
			line: "[debug] me: invalid character 'n' looking for beginning of object key string",
			want: true,
		},
		{
			name: "unprefixed unmarshal diagnostic",
			line: "json: cannot unmarshal number into Go value of type []main.workspaceSummary",
		},
		{
			name: "unprefixed invalid character diagnostic",
			line: "invalid character 'n' looking for beginning of value",
		},
		{
			name: "unprefixed unexpected end diagnostic",
			line: "unexpected end of json input",
		},
		{
			name: "non command prefix",
			line: "server error: json: cannot unmarshal number into Go value of type []main.workspaceSummary",
		},
		{
			name: "body prefix invalid character",
			line: "body: invalid character 'n' looking for beginning of value",
		},
		{
			name: "command prefix text before diagnostic",
			line: "list workspaces: failed: invalid character 'n' looking for beginning of value",
		},
		{
			name: "http debug line with decode text",
			line: `[debug] http: GET /api/workspaces status=302 body={"message":"json: cannot unmarshal number"}`,
		},
		{
			name: "http debug response body without body marker",
			line: `[debug] list workspaces: GET /api/workspaces returned 429: {"error": "json: cannot unmarshal number"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := goJSONDecodeFailureLine(tc.line); got != tc.want {
				t.Fatalf("goJSONDecodeFailureLine(%q) = %v, want %v", tc.line, got, tc.want)
			}
		})
	}
}

func TestMergedLoginProfileAllowlistAndWorkspaceIDStripping(t *testing.T) {
	env := newTestEnv(t)
	target, err := ParseCredentialTarget("https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	validRaw := map[string]json.RawMessage{
		"server_url":   json.RawMessage(`"https://example.test"`),
		"token":        json.RawMessage(`"pat-new"`),
		"workspace_id": json.RawMessage(`"ws-auto-selected"`),
	}
	isolated := ProfileConfig{Token: "pat-new", ServerURL: "https://example.test", Raw: validRaw}
	if err := verifyReadbackFields(isolated, target); err != nil {
		t.Fatalf("verified 3-key profile rejected: %v", err)
	}
	for _, unknown := range []string{"user", "user_id", "email", "theme"} {
		badRaw := map[string]json.RawMessage{
			"server_url": json.RawMessage(`"https://example.test"`),
			"token":      json.RawMessage(`"pat-new"`),
		}
		badRaw[unknown] = json.RawMessage(`"x"`)
		if err := verifyReadbackFields(ProfileConfig{Raw: badRaw}, target); err == nil {
			t.Fatalf("unknown profile field %q was accepted", unknown)
		}
	}
	path, _ := profileConfigPath(env.cfg.Home, "main")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	old := []byte(`{"token":"old","server_url":"https://example.test","workspace_id":"old-ws","theme":"dark"}`)
	if err := os.WriteFile(path, old, 0o640); err != nil {
		t.Fatal(err)
	}
	original, err := snapshotProfileFile(path)
	if err != nil {
		t.Fatal(err)
	}
	candidate, err := mergedLoginProfileCandidate(original, isolated)
	if err != nil {
		t.Fatalf("mergedLoginProfileCandidate: %v", err)
	}
	if err := (&RuntimeController{}).publishMergedLoginProfile(path, original, candidate); err != nil {
		t.Fatalf("publishMergedLoginProfile: %v", err)
	}
	raw, _ := os.ReadFile(path)
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, ok := fields["workspace_id"]; ok {
		t.Fatalf("workspace_id survived merge: %s", raw)
	}
	if string(fields["token"]) != `"pat-new"` || string(fields["server_url"]) != `"https://example.test"` || string(fields["theme"]) != `"dark"` {
		t.Fatalf("merged profile wrong: %s", raw)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode changed: %o", info.Mode().Perm())
	}
}

func TestSavedAndEffectiveMismatchReportsNeedLoginWithOldLoginAndDaemonInfo(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "daemon-script")
	body := "#!/bin/sh\n" +
		"if [ \"$3\" = \"daemon\" ] && [ \"$4\" = \"status\" ]; then echo '{\"status\":\"running\"}'; exit 0; fi\n" +
		"if [ \"$3\" = \"daemon\" ] && [ \"$4\" = \"start\" ]; then exec sleep 30; fi\n" +
		"exit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.DaemonStartGrace = 300 * time.Millisecond
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-old")
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":"pat-old","server_url":%q}`, target.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.store.Update(func(st *State) error {
		st.Connections.Multica.Effective = copyConnectionRecord(st.Connections.Multica.Saved)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.startDaemonOwned(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	view := srv.runtime.pageView()
	if view.Status.State != MulticaStateRunning {
		t.Fatalf("precondition status = %+v", view.Status)
	}
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-new"}); err != nil {
		t.Fatal(err)
	}
	view = srv.runtime.pageView()
	if view.Status.State != MulticaStateNeedLogin || view.Status.Label != "待登录" {
		t.Fatalf("saved/effective mismatch while daemon running status = %+v", view.Status)
	}
	if !strings.Contains(view.Status.Reason, "旧登录仍然生效") || !strings.Contains(view.Status.Reason, "daemon 仍在使用旧登录运行") {
		t.Fatalf("mismatch reason lacks old login/daemon detail: %q", view.Status.Reason)
	}
	if !view.Daemon.Running {
		t.Fatal("precondition: daemon should still be running old login")
	}
	if notice := overviewNoticeFor(view); notice == nil || notice.Priority != "待登录" {
		t.Fatalf("overview notice = %+v, want 待登录", notice)
	}
	if err := srv.runtime.stopDaemonOwned(); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-new-2"}); err != nil {
		t.Fatal(err)
	}
	view = srv.runtime.pageView()
	if view.Status.State != MulticaStateNeedLogin || view.Status.Label != "待登录" {
		t.Fatalf("saved/effective mismatch without daemon status = %+v", view.Status)
	}
	if !strings.Contains(view.Status.Reason, "旧登录仍然生效") || !strings.Contains(view.Status.Reason, "daemon 未在运行") {
		t.Fatalf("mismatch reason lacks old login/daemon detail: %q", view.Status.Reason)
	}
}

func TestDaemonStartImmediateExitReturnsErrorBeforeGraceWindow(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	cfg.DaemonStartGrace = 5 * time.Second
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://effective.example")
	started := time.Now()
	err := runner.Start(ConnectionModeTakeover, target, "fp")
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("Start returned success for an immediate daemon exit")
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("Start waited for grace window instead of detecting exit: %v", elapsed)
	}
	if runner.Running() {
		t.Fatal("runner still reports running after immediate exit")
	}
	status := runner.StatusView()
	if status.LastExit == "" || status.Failure == nil {
		t.Fatalf("immediate exit not recorded as failure: %+v", status)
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

func TestPendingForwardFailureLeavesJournalAndSwitchesReadOnlyUntilRestart(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-before")
	paths := RuntimeContractForHome(env.cfg.Home)
	stateBefore, err := os.ReadFile(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	markerBefore, err := os.ReadFile(paths.Marker)
	if err != nil {
		t.Fatal(err)
	}
	store := srv.runtime.store
	calls := 0
	store.beforeWriteState = func(*State) error {
		calls++
		return errors.New("synthetic state write failure")
	}
	err = srv.runtime.restoreExternal()
	if err == nil || !errors.Is(err, ErrRuntimeTransitionPending) {
		t.Fatalf("restoreExternal error = %v, want transition pending", err)
	}
	if calls != 2 {
		t.Fatalf("forward commit calls = %d, want initial + one retry", calls)
	}
	if store.beforeWriteState = nil; srv.runtime.recoveryErr() == nil || !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeTransitionPending) {
		t.Fatalf("recovery error = %v", srv.runtime.recoveryErr())
	}
	pendingRawBefore, err := os.ReadFile(paths.Pending)
	if err != nil {
		t.Fatal(err)
	}
	pending, exists, loadErr := LoadRuntimeModePending(paths.Pending)
	if loadErr != nil || !exists || pending.Mode != ConnectionModeInherited || !pending.DeleteCredentials {
		t.Fatalf("pending after failure exists=%v loadErr=%v pending=%+v", exists, loadErr, pending)
	}
	stateAfter, err := os.ReadFile(env.cfg.StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(stateBefore, stateAfter) {
		t.Fatal("state bytes changed after failed pending forward commit")
	}
	snapshotAfter, err := store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	markerAfter, err := os.ReadFile(paths.Marker)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(markerBefore, markerAfter) {
		t.Fatal("marker was not advanced before the state write failure")
	}
	marker, markerExists, markerErr := LoadTakeoverMarker(paths.Marker)
	if markerErr != nil || !markerExists {
		t.Fatalf("marker load err=%v exists=%v", markerErr, markerExists)
	}
	markerMode, _ := marker.ModeFor(ServiceMultica)
	if markerMode != ConnectionModeInherited {
		t.Fatalf("marker mode = %q, want inherited", markerMode)
	}
	// Later writes are rejected and must not overwrite the pending journal.
	saveErr := srv.runtime.saveConnection(SaveConnectionInput{Target: "https://example.test", PAT: "pat-next"})
	if saveErr == nil || runtimeBlockedMessage(saveErr, nil) != "模式切换尚未完成" {
		t.Fatalf("save while pending failed = %v (msg %q)", saveErr, runtimeBlockedMessage(saveErr, nil))
	}
	pendingRawAfter, err := os.ReadFile(paths.Pending)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pendingRawBefore, pendingRawAfter) {
		t.Fatal("later save overwrote the pending journal")
	}
	// Restart reconciles the baseline pending transaction and removes it.
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	if restarted.runtime.recoveryErr() != nil {
		t.Fatalf("restart recovery = %v", restarted.runtime.recoveryErr())
	}
	if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
		t.Fatalf("pending after restart exists=%v err=%v", exists, loadErr)
	}
	final, err := restarted.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if final.Revision <= snapshotAfter.Revision {
		t.Fatalf("restart did not advance state revision: before=%d after=%d", snapshotAfter.Revision, final.Revision)
	}
	if final.Connections.Multica.Mode != ConnectionModeInherited || final.Connections.Multica.Saved != nil || final.Connections.Multica.Effective != nil {
		t.Fatalf("reconciled multica state = %+v", final.Connections.Multica)
	}
	if count := countMulticaPATCredentials(final); count != 0 {
		t.Fatalf("reconciled state retained %d multica PAT credentials", count)
	}
}

func TestPendingForwardCommitRetriesOnceWithinLock(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-retry")
	store := srv.runtime.store
	calls := 0
	store.beforeWriteState = func(*State) error {
		calls++
		if calls == 1 {
			return errors.New("synthetic first state write failure")
		}
		return nil
	}
	if err := srv.runtime.restoreExternal(); err != nil {
		t.Fatalf("restoreExternal with one retryable failure = %v", err)
	}
	if calls != 2 || srv.runtime.recoveryErr() != nil {
		t.Fatalf("calls=%d recovery=%v", calls, srv.runtime.recoveryErr())
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	if _, exists, err := LoadRuntimeModePending(paths.Pending); err != nil || exists {
		t.Fatalf("pending remained exists=%v err=%v", exists, err)
	}
	snapshot, _ := store.Snapshot()
	if snapshot.Connections.Multica.Mode != ConnectionModeInherited || snapshot.Connections.Multica.Saved != nil {
		t.Fatalf("state = %+v", snapshot.Connections.Multica)
	}
}

func TestPendingCandidateValidationFailureLeavesWritableAndZeroWrite(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*RuntimeModePending, State)
	}{
		{
			name: "shape",
			mutate: func(p *RuntimeModePending, _ State) {
				p.Version = 1
			},
		},
		{
			name: "profile field",
			mutate: func(p *RuntimeModePending, _ State) {
				p.Snapshot.Saved.Profile = "other"
			},
		},
		{
			name: "credential reference",
			mutate: func(p *RuntimeModePending, snapshot State) {
				p.Snapshot.Saved.CredentialVersion = snapshot.Connections.Multica.Saved.CredentialVersion + 100
			},
		},
		{
			name: "revision mismatch",
			mutate: func(p *RuntimeModePending, snapshot State) {
				p.BaselineRevision = snapshot.Revision + 10
				p.TargetRevision = snapshot.Revision + 11
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			saveTestConnection(t, srv, "https://example.test", "pat-candidate")
			snapshot, err := srv.runtime.store.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			pending := RuntimeModePending{
				Version: RuntimeModePendingVersion, Service: ServiceMultica,
				BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
				Mode: ConnectionModeTakeover,
				Snapshot: ServiceConnectionState{
					Mode:  ConnectionModeTakeover,
					Saved: copyConnectionRecord(snapshot.Connections.Multica.Saved),
				},
			}
			tc.mutate(&pending, snapshot)
			paths := RuntimeContractForHome(env.cfg.Home)
			stateBefore, _ := os.ReadFile(env.cfg.StateFile)
			markerBefore, _ := os.ReadFile(paths.Marker)
			if err := srv.runtime.commitPendingLocked(pending); err == nil {
				t.Fatal("invalid candidate committed")
			}
			if srv.runtime.recoveryErr() != nil {
				t.Fatalf("candidate validation switched to read-only: %v", srv.runtime.recoveryErr())
			}
			if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
				t.Fatalf("candidate failure wrote pending exists=%v err=%v", exists, loadErr)
			}
			assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
			assertFileBytesEqual(t, paths.Marker, markerBefore)
		})
	}
	t.Run("state read error", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		snapshot, err := srv.runtime.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode: ConnectionModeInherited, Snapshot: ServiceConnectionState{Mode: ConnectionModeInherited},
			DeleteCredentials: true,
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		if err := os.Remove(env.cfg.StateFile); err != nil {
			t.Fatal(err)
		}
		if err := srv.runtime.commitPendingLocked(pending); err == nil {
			t.Fatal("state read error did not fail commit")
		}
		if srv.runtime.recoveryErr() != nil {
			t.Fatalf("state read error switched to read-only: %v", srv.runtime.recoveryErr())
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("state read error wrote pending exists=%v err=%v", exists, loadErr)
		}
	})
}

func TestPendingThirdMarkerModeIsZeroWriteAndManualRecovery(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		paths := RuntimeContractForHome(env.cfg.Home)
		if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, ConnectionModeDisabled); err != nil {
			t.Fatal(err)
		}
		cleanup := RuntimeProfileCleanup{
			Version: 1, Service: ServiceMultica, Profile: "main",
			TokenDigest: strings.Repeat("a", 64),
		}
		if err := WriteRuntimeProfileCleanup(paths.Cleanup, cleanup); err != nil {
			t.Fatal(err)
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		cleanupBefore, _ := os.ReadFile(paths.Cleanup)
		err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-third-mode"})
		if !errors.Is(err, ErrRuntimeStateMismatch) {
			t.Fatalf("save with third marker mode err=%v, want ErrRuntimeStateMismatch", err)
		}
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeStateMismatch) {
			t.Fatalf("save recovery=%v, want ErrRuntimeStateMismatch", srv.runtime.recoveryErr())
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("save wrote pending exists=%v err=%v", exists, loadErr)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		assertFileBytesEqual(t, paths.Cleanup, cleanupBefore)
		after, _ := srv.runtime.store.Snapshot()
		if count := countMulticaPATCredentials(after); count != 0 {
			t.Fatalf("save sealed PAT with third marker mode: count=%d", count)
		}
	})
	t.Run("restore", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-restore-third")
		paths := RuntimeContractForHome(env.cfg.Home)
		marker, exists, err := LoadTakeoverMarker(paths.Marker)
		if err != nil || !exists {
			t.Fatalf("marker load exists=%v err=%v", exists, err)
		}
		if _, err := WriteTakeoverMarkerForService(paths.Marker, marker, exists, "main", ServiceMultica, ConnectionModeDisabled); err != nil {
			t.Fatal(err)
		}
		cleanup := RuntimeProfileCleanup{
			Version: 1, Service: ServiceMultica, Profile: "main",
			TokenDigest: strings.Repeat("b", 64),
		}
		if err := WriteRuntimeProfileCleanup(paths.Cleanup, cleanup); err != nil {
			t.Fatal(err)
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		cleanupBefore, _ := os.ReadFile(paths.Cleanup)
		if err := srv.runtime.restoreExternal(); !errors.Is(err, ErrRuntimeStateMismatch) {
			t.Fatalf("restore with third marker mode err=%v, want ErrRuntimeStateMismatch", err)
		}
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeStateMismatch) {
			t.Fatalf("restore recovery=%v, want ErrRuntimeStateMismatch", srv.runtime.recoveryErr())
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("restore wrote pending exists=%v err=%v", exists, loadErr)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		assertFileBytesEqual(t, paths.Cleanup, cleanupBefore)
		after, _ := srv.runtime.store.Snapshot()
		if count := countMulticaPATCredentials(after); count != 1 {
			t.Fatalf("restore changed credentials: count=%d", count)
		}
	})
}

func TestSaveWithCorruptMarkerDoesNotSealPATOrDeleteCleanup(t *testing.T) {
	srv, env := startBEnv(t, nil)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-old-marker")
	paths := RuntimeContractForHome(env.cfg.Home)
	cleanup := RuntimeProfileCleanup{
		Version: 1, Service: ServiceMultica, Profile: "main",
		TokenDigest: strings.Repeat("c", 64),
	}
	if err := WriteRuntimeProfileCleanup(paths.Cleanup, cleanup); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte("{not-json")
	if err := os.WriteFile(paths.Marker, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	cleanupBefore, _ := os.ReadFile(paths.Cleanup)
	err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-new-marker"})
	if !errors.Is(err, ErrRuntimeMarkerCorrupt) {
		t.Fatalf("save with corrupt marker err=%v, want ErrRuntimeMarkerCorrupt", err)
	}
	if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeMarkerCorrupt) {
		t.Fatalf("save recovery=%v, want ErrRuntimeMarkerCorrupt", srv.runtime.recoveryErr())
	}
	if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
		t.Fatalf("corrupt marker save wrote pending exists=%v err=%v", exists, loadErr)
	}
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	assertFileBytesEqual(t, paths.Marker, corrupt)
	assertFileBytesEqual(t, paths.Cleanup, cleanupBefore)
	after, _ := srv.runtime.store.Snapshot()
	if count := countMulticaPATCredentials(after); count != 1 {
		t.Fatalf("corrupt marker save sealed PAT: count=%d", count)
	}
}

func TestStartupRecoversCommittedPendingBeforeResidualCleanupDeletion(t *testing.T) {
	srv, env := startBEnv(t, nil)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-residual-cleanup")
	snapshot, err := srv.runtime.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
		Mode: ConnectionModeInherited, Snapshot: ServiceConnectionState{Mode: ConnectionModeInherited},
		DeleteCredentials: true,
	}
	if err := srv.runtime.applyPendingState(pending, pending.BaselineRevision); err != nil {
		t.Fatal(err)
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	marker, exists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil || !exists {
		t.Fatalf("marker load exists=%v err=%v", exists, err)
	}
	if _, err := WriteTakeoverMarkerForService(paths.Marker, marker, exists, "main", ServiceMultica, ConnectionModeInherited); err != nil {
		t.Fatal(err)
	}
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	if err := WriteRuntimeProfileCleanup(paths.Cleanup, RuntimeProfileCleanup{
		Version: 1, Service: ServiceMultica, Profile: "main",
		TokenDigest: strings.Repeat("d", 64),
	}); err != nil {
		t.Fatal(err)
	}
	srv.Close()

	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.runtime.recoveryErr() != nil {
		t.Fatalf("restart recovery=%v", restarted.runtime.recoveryErr())
	}
	if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
		t.Fatalf("pending remained exists=%v err=%v", exists, loadErr)
	}
	if _, exists, loadErr := LoadRuntimeProfileCleanup(paths.Cleanup); loadErr != nil || exists {
		t.Fatalf("residual cleanup remained exists=%v err=%v", exists, loadErr)
	}
	after, _ := restarted.runtime.store.Snapshot()
	if after.Connections.Multica.Mode != ConnectionModeInherited || len(after.Credentials) != 0 {
		t.Fatalf("recovered state mode=%s creds=%d", after.Connections.Multica.Mode, len(after.Credentials))
	}
}

func TestStartupPreflightPendingCasesDoNotAdvanceSnapshot(t *testing.T) {
	t.Run("missing snapshot with pending", func(t *testing.T) {
		env := newTestEnv(t)
		paths := RuntimeContractForHome(env.cfg.Home)
		if err := os.MkdirAll(filepath.Dir(paths.Pending), 0o700); err != nil {
			t.Fatal(err)
		}
		target, _ := ParseCredentialTarget("https://example.test")
		pending := RuntimeModePending{
			Version: 2, Service: ServiceMultica, BaselineRevision: 1, TargetRevision: 2,
			Mode: ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode: ConnectionModeTakeover,
				Saved: &ConnectionRecord{
					Target: target, Profile: "main",
					CredentialField: "pat", CredentialVersion: 1,
				},
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		pendingBefore, _ := os.ReadFile(paths.Pending)
		srv, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeTransitionPending) {
			t.Fatalf("recovery = %v", srv.runtime.recoveryErr())
		}
		if _, statErr := os.Stat(env.cfg.StateFile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("state file was created: %v", statErr)
		}
		pendingAfter, _ := os.ReadFile(paths.Pending)
		if !bytes.Equal(pendingBefore, pendingAfter) {
			t.Fatal("pending changed during rejected startup")
		}
		if _, exists, loadErr := LoadTakeoverMarker(paths.Marker); loadErr != nil || exists {
			t.Fatalf("marker created exists=%v err=%v", exists, loadErr)
		}
		view := srv.runtime.pageView()
		if view.Status.State != MulticaStateRecovery || view.Status.Label != "需人工恢复" {
			t.Fatalf("status = %+v", view.Status)
		}
	})
	t.Run("other service pending", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		paths := RuntimeContractForHome(env.cfg.Home)
		target, err := ParseCredentialTarget("https://magpie.example")
		if err != nil {
			t.Fatal(err)
		}
		if err := srv.runtime.store.PutCredential(ServiceMagpie, magpieKeyField, target, 1, []byte("synthetic-magpie-key")); err != nil {
			t.Fatal(err)
		}
		before, err := srv.runtime.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		multicaBefore := before.Connections.Multica
		srv.Close()
		record := &ConnectionRecord{
			Target: target, CredentialField: magpieKeyField, CredentialVersion: 1,
		}
		pending := RuntimeModePending{
			Version: 2, Service: ServiceMagpie, BaselineRevision: before.Revision, TargetRevision: before.Revision + 1,
			Mode: ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode:  ConnectionModeTakeover,
				Saved: record, Effective: copyConnectionRecord(record),
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(restarted.Close)
		if restarted.runtime.recoveryErr() != nil {
			t.Fatalf("recovery = %v", restarted.runtime.recoveryErr())
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("magpie pending not removed exists=%v err=%v", exists, loadErr)
		}
		after, err := restarted.runtime.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if after.Revision < pending.TargetRevision || after.Connections.Magpie.Mode != ConnectionModeTakeover ||
			after.Connections.Magpie.Saved == nil || after.Connections.Magpie.Effective == nil {
			t.Fatalf("magpie pending state not forward-filled: revision=%d magpie=%+v", after.Revision, after.Connections.Magpie)
		}
		if after.Connections.Multica != multicaBefore {
			t.Fatalf("magpie pending changed multica mode: %+v", after.Connections.Multica)
		}
		marker, exists, loadErr := LoadTakeoverMarker(paths.Marker)
		if loadErr != nil || !exists {
			t.Fatalf("marker missing exists=%v err=%v", exists, loadErr)
		}
		if mode, modeErr := RuntimeServiceMode(marker, exists, ServiceMagpie); modeErr != nil || mode != ConnectionModeTakeover {
			t.Fatalf("marker magpie mode=%q err=%v", mode, modeErr)
		}
		if mode, modeErr := RuntimeServiceMode(marker, exists, ServiceMultica); modeErr != nil || mode != ConnectionModeInherited {
			t.Fatalf("marker multica mode=%q err=%v", mode, modeErr)
		}
	})
}

func TestRecoveryNegativeCasesLeaveMarkerStateProfileAndPendingUntouched(t *testing.T) {
	t.Run("invalid raw pending duplicates", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		saveTestConnection(t, srv, "https://example.test", "pat-marker-state")
		paths := RuntimeContractForHome(env.cfg.Home)
		profilePath, _ := profileConfigPath(env.cfg.Home, "main")
		if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
			t.Fatal(err)
		}
		profileBefore := []byte(`{"token":"pat-marker-state","server_url":"https://example.test","theme":"dark"}`)
		if err := os.WriteFile(profilePath, profileBefore, 0o640); err != nil {
			t.Fatal(err)
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		srv.Close()
		invalid := []byte(`{"version":2,"service":"multica","service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"}}`)
		if err := os.WriteFile(paths.Pending, invalid, 0o600); err != nil {
			t.Fatal(err)
		}
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(restarted.Close)
		if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeMarkerCorrupt) {
			t.Fatalf("recovery = %v", restarted.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		assertFileBytesEqual(t, profilePath, profileBefore)
		assertFileBytesEqual(t, paths.Pending, invalid)
	})
	t.Run("pending cleanup profile mismatch", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		saveTestConnection(t, srv, "https://example.test", "pat-cleanup-profile")
		paths := RuntimeContractForHome(env.cfg.Home)
		profilePath, _ := profileConfigPath(env.cfg.Home, "main")
		if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
			t.Fatal(err)
		}
		profileBefore := []byte(`{"token":"pat-cleanup-profile","server_url":"https://example.test"}`)
		if err := os.WriteFile(profilePath, profileBefore, 0o600); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := srv.runtime.store.Snapshot()
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		srv.Close()
		pending := RuntimeModePending{
			Version: 2, Service: ServiceMultica, BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
			DeleteCredentials: true,
			Cleanup: &RuntimePendingCleanup{
				Profile: "other", TokenDigest: strings.Repeat("a", 64),
				RequestedAt: "2026-12-23T08:30:00Z",
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		pendingBefore, _ := os.ReadFile(paths.Pending)
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(restarted.Close)
		if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeMarkerCorrupt) {
			t.Fatalf("recovery = %v", restarted.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		assertFileBytesEqual(t, profilePath, profileBefore)
		assertFileBytesEqual(t, paths.Pending, pendingBefore)
	})
	t.Run("marker ownership profile mismatch", func(t *testing.T) {
		env := newTestEnv(t)
		env.cfg.Profile = "work"
		paths := RuntimeContractForHome(env.cfg.Home)
		store := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.cfg.Now)
		if err := store.Start(); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := store.Snapshot()
		if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeDisabled); err != nil {
			t.Fatal(err)
		}
		pending := RuntimeModePending{
			Version: 2, Service: ServiceMultica, BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
			DeleteCredentials: true,
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		pendingBefore, _ := os.ReadFile(paths.Pending)
		srv, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(srv.Close)
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeStateMismatch) {
			t.Fatalf("recovery = %v", srv.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		assertFileBytesEqual(t, paths.Pending, pendingBefore)
		workProfile, _ := profileConfigPath(env.cfg.Home, "work")
		if _, statErr := os.Stat(workProfile); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("work profile was touched: %v", statErr)
		}
	})
}

func TestInheritedMulticaIgnoresMarkerProfileAndPreservesMagpieMode(t *testing.T) {
	srv, env := startBEnv(t, func(env *testEnv) {
		env.cfg.Profile = "work"
		paths := RuntimeContractForHome(env.cfg.Home)
		if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMagpie, RuntimeModeTakeover); err != nil {
			t.Fatal(err)
		}
	})
	if srv.runtime.recoveryErr() != nil {
		t.Fatalf("startup recovery = %v", srv.runtime.recoveryErr())
	}
	view := srv.runtime.pageView()
	if view.Profile != "work" || view.Status.Mode != ConnectionModeInherited {
		t.Fatalf("initial view profile=%q mode=%q", view.Profile, view.Status.Mode)
	}
	saveTestConnection(t, srv, "https://example.test", "pat-work")
	paths := RuntimeContractForHome(env.cfg.Home)
	marker, exists, err := LoadTakeoverMarker(paths.Marker)
	if err != nil || !exists {
		t.Fatalf("marker load exists=%v err=%v", exists, err)
	}
	if marker.Profile != "work" {
		t.Fatalf("marker profile = %q, want work", marker.Profile)
	}
	multicaMode, _ := marker.ModeFor(ServiceMultica)
	magpieMode, _ := marker.ModeFor(ServiceMagpie)
	if multicaMode != ConnectionModeTakeover || magpieMode != ConnectionModeTakeover {
		t.Fatalf("marker modes multica=%q magpie=%q", multicaMode, magpieMode)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Saved == nil || snapshot.Connections.Multica.Saved.Profile != "work" {
		t.Fatalf("saved = %+v", snapshot.Connections.Multica.Saved)
	}
}

func TestClearUsesActualEffectiveVersionAndPreservesUserProfileFields(t *testing.T) {
	srv, env := startBEnv(t, nil)
	targetURL := "https://example.test"
	saveTestConnection(t, srv, targetURL, "pat-a")
	if err := srv.runtime.store.Update(func(st *State) error {
		st.Connections.Multica.Effective = copyConnectionRecord(st.Connections.Multica.Saved)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	saveTestConnection(t, srv, targetURL, "pat-b")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	profileRaw := fmt.Sprintf(`{"token":"pat-a","server_url":%q,"user_id":"u1","user":"alice","email":"a@example.test","username":"alice","name":"Alice","theme":"dark","workspace_id":"w1"}`, targetURL)
	if err := os.WriteFile(profilePath, []byte(profileRaw), 0o640); err != nil {
		t.Fatal(err)
	}
	preview, err := srv.runtime.clearPreview()
	if err != nil {
		t.Fatal(err)
	}
	if !preview.ProfileMatchesWeb {
		t.Fatalf("clear preview should match effective version A: %+v", preview)
	}
	if err := srv.runtime.clearCredentials(true); err != nil {
		t.Fatalf("clearCredentials: %v", err)
	}
	raw, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("profile after cleanup invalid: %v raw=%s", err, raw)
	}
	if _, ok := fields["token"]; ok {
		t.Fatalf("token survived cleanup: %s", raw)
	}
	if _, ok := fields["server_url"]; ok {
		t.Fatalf("server_url survived cleanup: %s", raw)
	}
	for key, want := range map[string]string{
		"user_id": "u1", "user": "alice", "email": "a@example.test",
		"username": "alice", "name": "Alice", "theme": "dark", "workspace_id": "w1",
	} {
		if got, _ := fields[key].(string); got != want {
			t.Fatalf("profile field %s = %v, want %q; raw=%s", key, fields[key], want, raw)
		}
	}
	info, _ := os.Stat(profilePath)
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("profile mode changed to %o", info.Mode().Perm())
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Mode != ConnectionModeDisabled {
		t.Fatalf("mode after clear = %q", snapshot.Connections.Multica.Mode)
	}
	if count := countMulticaPATCredentials(snapshot); count != 0 {
		t.Fatalf("credentials after clear = %d", count)
	}
}

func TestMergedLoginProfileCandidatePrePublishErrorLeavesProfileUntouched(t *testing.T) {
	env := newTestEnv(t)
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	original := []byte(`{"theme":"dark","user":"alice"}`)
	if err := os.WriteFile(profilePath, original, 0o640); err != nil {
		t.Fatal(err)
	}
	infoBefore, _ := os.Stat(profilePath)
	rawURL, _ := json.Marshal("https://example.test")
	isolated := ProfileConfig{Raw: map[string]json.RawMessage{"server_url": rawURL}}
	snapshot, err := snapshotProfileFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mergedLoginProfileCandidate(snapshot, isolated); err == nil {
		t.Fatal("merge without token succeeded")
	}
	assertFileBytesEqual(t, profilePath, original)
	infoAfter, _ := os.Stat(profilePath)
	if infoAfter.Mode().Perm() != 0o640 || !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("profile metadata changed: mode=%o before=%v after=%v", infoAfter.Mode().Perm(), infoBefore.ModTime(), infoAfter.ModTime())
	}
}

func TestLoginExecRestoresProfileWhenStateCommitFails(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-saved")
	profilePath, before := originalProfile(t, env, target)
	infoBefore, _ := os.Stat(profilePath)
	store := restarted.runtime.store
	store.beforeWriteState = func(*State) error { return errors.New("synthetic state commit failure") }
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-attempt", "", "main", nil)
	store.beforeWriteState = nil
	if failure == nil || failure.Class != FailureUnknown || !strings.Contains(failure.Reason, "已恢复原 profile") {
		t.Fatalf("login failure = %+v", failure)
	}
	assertFileBytesEqual(t, profilePath, before)
	infoAfter, _ := os.Stat(profilePath)
	if infoAfter.Mode().Perm() != 0o640 {
		t.Fatalf("profile mode = %o, want 640", infoAfter.Mode().Perm())
	}
	if !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatal("profile mtime changed despite rollback")
	}
	snapshot, _ := restarted.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Effective != nil {
		t.Fatalf("effective written despite state failure: %+v", snapshot.Connections.Multica.Effective)
	}
	if snapshot.LastLogin != nil {
		t.Fatalf("last login changed despite state failure: %+v", snapshot.LastLogin)
	}
}

func TestCLIFailureBodyMarkersNeverReachFailuresPageJSONOrStreams(t *testing.T) {
	srv, env := startBEnv(t, nil)
	const bodyMarker = "synthetic-login-body-marker"
	const patMarker = "pat-login-marker"
	const stdoutMarker = "synthetic-login-stdout-marker"
	script := filepath.Join(env.dir, "fake-multica")
	writeFakeMultica(t, script, `cat >/dev/null
echo '[debug] http: POST https://example.test/v1/status status=401 body={"credential":"`+bodyMarker+`","token":"`+patMarker+`"}' >&2
echo '`+stdoutMarker+`'
exit 3`)
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	target, _ := ParseCredentialTarget("https://example.test")
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, patMarker, "", "main", nil)
	if failure == nil || failure.Class != FailureCredentialRejected {
		t.Fatalf("failure = %+v, want %q", failure, FailureCredentialRejected)
	}
	failureJSON, _ := json.Marshal(failure)
	for _, marker := range []string{bodyMarker, patMarker, stdoutMarker} {
		if strings.Contains(string(failureJSON), marker) {
			t.Fatalf("failure leaked marker %q: %s", marker, failureJSON)
		}
	}
	pageJSON, _ := json.Marshal(restarted.runtime.pageView())
	for _, marker := range []string{bodyMarker, patMarker, stdoutMarker} {
		if strings.Contains(string(pageJSON), marker) {
			t.Fatalf("page JSON leaked login marker %q: %s", marker, pageJSON)
		}
	}
	if strings.Contains(env.stdout.String()+env.stderr.String(), bodyMarker) ||
		strings.Contains(env.stdout.String()+env.stderr.String(), patMarker) ||
		strings.Contains(env.stdout.String()+env.stderr.String(), stdoutMarker) {
		t.Fatalf("server streams leaked CLI output: stdout=%q stderr=%q", env.stdout.String(), env.stderr.String())
	}
}

func TestWorkspaceSwitchFailureReturnsSanitizedClassWithoutBodyMarkers(t *testing.T) {
	srv, env := startBEnv(t, nil)
	const bodyMarker = "synthetic-workspace-body-marker"
	const stdoutMarker = "synthetic-workspace-stdout-marker"
	script := filepath.Join(env.dir, "fake-multica")
	writeFakeMultica(t, script, `echo '[debug] http: POST https://example.test/v1/workspaces/switch status=403 body={"marker":"`+bodyMarker+`"}' >&2
echo '`+stdoutMarker+`'
exit 3`)
	target, _ := ParseCredentialTarget("https://example.test")
	failure := srv.runtime.switchWorkspaceCLI(ConnectionModeTakeover, target, "ws-one")
	if failure == nil || failure.Class != FailureForbidden {
		t.Fatalf("failure = %+v", failure)
	}
	failureJSON, _ := json.Marshal(failure)
	for _, marker := range []string{bodyMarker, stdoutMarker} {
		if strings.Contains(string(failureJSON), marker) {
			t.Fatalf("workspace failure leaked marker %q: %s", marker, failureJSON)
		}
	}
	pageJSON, _ := json.Marshal(srv.runtime.pageView())
	for _, marker := range []string{bodyMarker, stdoutMarker} {
		if strings.Contains(string(pageJSON), marker) {
			t.Fatalf("page JSON leaked workspace marker %q: %s", marker, pageJSON)
		}
	}
	combined := env.stdout.String() + env.stderr.String()
	if strings.Contains(combined, bodyMarker) || strings.Contains(combined, stdoutMarker) {
		t.Fatalf("server streams leaked workspace CLI output: %q", combined)
	}
}

func TestInheritedNoteReportsRunningDaemonWhenCredentialsUnrecognized(t *testing.T) {
	const daemonScript = `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then exec sleep 30; fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then echo '{"status":"running"}'; exit 0; fi
exit 0`
	const baseNote = "已恢复/处于继承外部配置模式：旧入口需等 Web 管理服务停止并释放运行锁后才会自动恢复使用。"
	const unrecognizedNote = baseNote + "现有 daemon 未切换到继承配置。"
	const token = "pat-inherited-synthetic"
	startInherited := func(t *testing.T, environToken string, startDaemon bool) *Server {
		t.Helper()
		srv, _ := startBEnv(t, func(env *testEnv) {
			env.cfg.DaemonStartGrace = 50 * time.Millisecond
			env.cfg.PATSecretFile = filepath.Join(env.dir, "missing-pat")
			if environToken != "" {
				env.cfg.Env = func(name string) string {
					if name == "MULTICA_TOKEN" {
						return environToken
					}
					return ""
				}
				env.cfg.Environ = func() []string {
					return []string{"PATH=/usr/bin:/bin", "MULTICA_TOKEN=" + environToken}
				}
			}
			writeFakeMultica(t, env.cfg.MulticaCLI, daemonScript)
		})
		if startDaemon {
			if err := srv.runtime.daemon.Start(ConnectionModeInherited, CredentialTarget{}, "synthetic-old-fingerprint"); err != nil {
				t.Fatalf("start fake daemon: %v", err)
			}
		}
		return srv
	}
	t.Run("unrecognized credentials with running daemon", func(t *testing.T) {
		srv := startInherited(t, "", true)
		view := srv.runtime.pageView()
		if !view.Daemon.Running || view.Effective.Active {
			t.Fatalf("daemon/effective = %+v / %+v, want running daemon and inactive effective", view.Daemon, view.Effective)
		}
		if view.InheritedNote != unrecognizedNote {
			t.Fatalf("inherited note = %q, want %q", view.InheritedNote, unrecognizedNote)
		}
	})
	t.Run("recognized inherited credentials with running daemon", func(t *testing.T) {
		srv := startInherited(t, token, true)
		view := srv.runtime.pageView()
		if !view.Daemon.Running || !view.Effective.Active {
			t.Fatalf("daemon/effective = %+v / %+v, want running daemon and active effective", view.Daemon, view.Effective)
		}
		if view.InheritedNote != baseNote {
			t.Fatalf("inherited note = %q, want %q", view.InheritedNote, baseNote)
		}
		if strings.Contains(view.InheritedNote, "现有 daemon 未切换到继承配置") {
			t.Fatalf("recognized inherited credentials note = %q, must not claim daemon did not switch", view.InheritedNote)
		}
	})
	t.Run("unrecognized credentials without running daemon", func(t *testing.T) {
		srv := startInherited(t, "", false)
		view := srv.runtime.pageView()
		if view.Daemon.Running || view.Effective.Active {
			t.Fatalf("daemon/effective = %+v / %+v, want stopped daemon and inactive effective", view.Daemon, view.Effective)
		}
		if view.InheritedNote != baseNote {
			t.Fatalf("inherited note = %q, want %q", view.InheritedNote, baseNote)
		}
	})
}

func TestPageJSONNeverExposesStartedForOrCredentialMarkersInInheritedAndTakeover(t *testing.T) {
	const daemonScript = `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then exec sleep 30; fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then echo '{"status":"running"}'; exit 0; fi
exit 0`
	assertNoFingerprint := func(t *testing.T, payload []byte, markers ...string) {
		t.Helper()
		text := string(payload)
		for _, marker := range append(markers, "started_for", "startedFor") {
			if marker != "" && strings.Contains(text, marker) {
				t.Fatalf("page JSON leaked marker %q: %s", marker, text)
			}
		}
	}
	t.Run("inherited", func(t *testing.T) {
		const tokenMarker = "pat-inherited-synthetic-marker"
		const oldFingerprint = "synthetic-inherited-started-for-fingerprint"
		srv, env := startBEnv(t, func(env *testEnv) {
			env.cfg.DaemonStartGrace = 50 * time.Millisecond
			env.cfg.Environ = func() []string {
				return []string{"PATH=/usr/bin:/bin", "MULTICA_TOKEN=" + tokenMarker}
			}
			writeFakeMultica(t, env.cfg.MulticaCLI, daemonScript)
		})
		profilePath, _ := profileConfigPath(env.cfg.Home, "main")
		if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(profilePath, []byte(`{"token":"`+tokenMarker+`","server_url":"https://example.test","theme":"dark"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := srv.runtime.daemon.Start(ConnectionModeInherited, CredentialTarget{}, oldFingerprint); err != nil {
			t.Fatalf("start fake daemon: %v", err)
		}
		snapshot, _ := srv.runtime.store.Snapshot()
		profileCfg, _ := readProfileConfig(env.cfg.Home, "main")
		current := srv.runtime.loginFingerprint(snapshot, profileCfg, ConnectionModeInherited)
		if current == "" || !srv.runtime.daemon.StartedForMismatch(current) {
			t.Fatalf("fingerprint current=%q mismatch=%v", current, srv.runtime.daemon.StartedForMismatch(current))
		}
		view := srv.runtime.pageView()
		if !view.Daemon.Running || view.Status.State != MulticaStateRestart {
			t.Fatalf("daemon/status = %+v / %+v", view.Daemon, view.Status)
		}
		payload, _ := json.Marshal(view)
		assertNoFingerprint(t, payload, tokenMarker, tokenFingerprint(tokenMarker), oldFingerprint, current)
	})
	t.Run("takeover", func(t *testing.T) {
		const tokenMarker = "pat-takeover-synthetic-marker"
		const oldFingerprint = "synthetic-takeover-started-for-fingerprint"
		srv, env := startBEnv(t, func(env *testEnv) {
			env.cfg.DaemonStartGrace = 50 * time.Millisecond
			writeFakeMultica(t, env.cfg.MulticaCLI, daemonScript)
		})
		target, err := ParseCredentialTarget("https://example.test")
		if err != nil {
			t.Fatal(err)
		}
		saveTestConnection(t, srv, target.String(), tokenMarker)
		profilePath, _ := profileConfigPath(env.cfg.Home, "main")
		if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(profilePath, []byte(`{"token":"`+tokenMarker+`","server_url":"https://example.test","theme":"dark"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, oldFingerprint); err != nil {
			t.Fatalf("start fake daemon: %v", err)
		}
		snapshot, _ := srv.runtime.store.Snapshot()
		profileCfg, _ := readProfileConfig(env.cfg.Home, "main")
		current := srv.runtime.loginFingerprint(snapshot, profileCfg, ConnectionModeTakeover)
		if current == "" || !srv.runtime.daemon.StartedForMismatch(current) {
			t.Fatalf("fingerprint current=%q mismatch=%v", current, srv.runtime.daemon.StartedForMismatch(current))
		}
		view := srv.runtime.pageView()
		if !view.Daemon.Running || view.Status.State != MulticaStateRestart {
			t.Fatalf("daemon/status = %+v / %+v", view.Daemon, view.Status)
		}
		payload, _ := json.Marshal(view)
		assertNoFingerprint(t, payload, tokenMarker, oldFingerprint, current)
	})
}

func TestDaemonStatusDropsArbitraryFreeTextAndExtraValues(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := "#!/bin/sh\n" +
		"echo '{\"status\":\"running synthetic-status-marker\",\"state\":\"stopped synthetic-state-marker\",\"version\":\"synthetic-version-marker\",\"device_name\":\"dev-test synthetic-device-marker\",\"secret_extra\":\"synthetic-extra-marker\",\"workspaces\":-5}'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	runner := NewDaemonRunner(cfg)
	if summary, ok := runner.queryStatus(ConnectionModeTakeover, CredentialTarget{}); ok {
		t.Fatalf("queryStatus accepted unknown status word: %+v", summary)
	}
	if streams := env.stdout.String() + env.stderr.String(); strings.Contains(streams, "synthetic-") {
		t.Fatalf("daemon status probe leaked output to server streams: %q", streams)
	}
	validBody := "#!/bin/sh\necho '{\"status\":\"stopped\",\"version\":\"multica 0.17.1\",\"device_name\":\"dev-test\",\"device_id\":\"device-123\",\"workspace_count\":2}'\n"
	if err := os.WriteFile(script, []byte(validBody), 0o755); err != nil {
		t.Fatal(err)
	}
	valid, ok := runner.queryStatus(ConnectionModeInherited, CredentialTarget{})
	if !ok || valid.Status != "stopped" || valid.Version != "0.17.1" || valid.Device != "dev-test" || valid.DeviceID != "device-123" || valid.Workspaces != 2 {
		t.Fatalf("valid sanitized summary = %+v ok=%v", valid, ok)
	}
}

func TestDaemonStatusQueryAcceptsOnlyExitZeroOrUnknownProfileExitOne(t *testing.T) {
	secretMarker := "synthetic-secret-extra-marker"
	cases := []struct {
		name       string
		body       string
		timeout    time.Duration
		wantOK     bool
		wantStatus string
	}{
		{name: "exit zero running", body: `echo '{"status":"running"}'; exit 0`, wantOK: true, wantStatus: "running"},
		{name: "exit zero stopped", body: `echo '{"status":"stopped"}'; exit 0`, wantOK: true, wantStatus: "stopped"},
		{name: "exit one unknown profile", body: `echo '{"status":"unknown_profile","secret_extra":"` + secretMarker + `"}'; exit 1`, wantOK: true, wantStatus: "unknown_profile"},
		{name: "exit one other status", body: `echo '{"status":"stopped"}'; exit 1`},
		{name: "exit one unknown status", body: `echo '{"status":"` + secretMarker + `"}'; exit 1`},
		{name: "exit one plain text", body: `echo '` + secretMarker + `'; exit 1`},
		{name: "exit two valid json", body: `echo '{"status":"running"}'; exit 2`},
		{name: "exit zero unknown status word", body: `echo '{"status":"` + secretMarker + `"}'; exit 0`},
		{name: "exit zero empty object", body: `echo '{}'; exit 0`},
		{name: "exit zero invalid json", body: `echo '` + secretMarker + `'; exit 0`},
		{name: "timeout", body: `exec sleep 5`, timeout: 80 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			script := filepath.Join(env.dir, "fake-multica")
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+tc.body+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cfg := env.cfg.withDefaults()
			cfg.MulticaCLI = script
			if tc.timeout > 0 {
				cfg.StatusTimeout = tc.timeout
			}
			summary, ok := NewDaemonRunner(cfg).queryStatus(ConnectionModeTakeover, CredentialTarget{})
			if ok != tc.wantOK {
				t.Fatalf("queryStatus ok=%v summary=%+v, want ok=%v", ok, summary, tc.wantOK)
			}
			if tc.wantOK && summary.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", summary.Status, tc.wantStatus)
			}
			payload, _ := json.Marshal(summary)
			if strings.Contains(string(payload), secretMarker) {
				t.Fatalf("summary leaked marker: %s", payload)
			}
			if streams := env.stdout.String() + env.stderr.String(); strings.Contains(streams, secretMarker) {
				t.Fatalf("streams leaked marker: %q", streams)
			}
		})
	}
}

func TestDaemonStatusViewKeepsOwnedLivenessButDropsNonConformingStatusDetail(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := `#!/bin/sh
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then exec sleep 30; fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then echo '{"status":"synthetic-status-marker","version":"multica 0.17.1","device_name":"dev-test"}'; exit 0; fi
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	cfg.DaemonStartGrace = 50 * time.Millisecond
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://example.test")
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = runner.Stop(time.Second) })
	view := runner.StatusView()
	if !view.Running || !view.Owned {
		t.Fatalf("owned child should keep running state: %+v", view)
	}
	if view.StatusSummary != "daemon 状态查询暂不可用" || view.Version != "" || view.Device != "" {
		t.Fatalf("nonconforming status published detail: %+v", view)
	}
	payload, _ := json.Marshal(view)
	if strings.Contains(string(payload), "synthetic-status-marker") {
		t.Fatalf("status view leaked marker: %s", payload)
	}
}

func TestDaemonStatusViewConcurrentWithStopAndStart(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := `#!/bin/sh
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then exec sleep 30; fi
if [ "$3" = "daemon" ] && [ "$4" = "status" ]; then echo '{"status":"running","version":"multica 0.17.1","device_name":"dev-test"}'; exit 0; fi
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	cfg.DaemonStartGrace = 20 * time.Millisecond
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://example.test")
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = runner.Stop(time.Second) })
	stopReader := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stopReader:
				return
			default:
				_ = runner.StatusView()
			}
		}
	}()
	for i := 0; i < 8; i++ {
		if err := runner.Stop(500 * time.Millisecond); err != nil {
			close(stopReader)
			wg.Wait()
			t.Fatalf("stop iteration %d: %v", i, err)
		}
		if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
			close(stopReader)
			wg.Wait()
			t.Fatalf("start iteration %d: %v", i, err)
		}
	}
	close(stopReader)
	wg.Wait()
}

func waitForTestCondition(t *testing.T, timeout time.Duration, description string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", description)
}

func TestShutdownCancelsInFlightLoginAndWaitsBeforeReleasingLock(t *testing.T) {
	srv, env := startBEnv(t, nil)
	logPath, target, stopListener := fakeMulticaWrapper(t, env, "tunnel-sleep")
	defer stopListener()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-shutdown")
	profilePath, before := originalProfile(t, env, target)
	infoBefore, _ := os.Stat(profilePath)
	release, err := restarted.runtime.beginWrite()
	if err != nil {
		t.Fatal(err)
	}
	op, err := restarted.runtime.ops.StartLoginOwned("session-shutdown", false, true, release)
	if err != nil {
		release()
		t.Fatalf("StartLoginOwned: %v", err)
	}
	waitForTestCondition(t, 2*time.Second, "login CLI start", func() bool {
		_, err := os.Stat(logPath)
		return err == nil
	})
	started := time.Now()
	restarted.Close()
	elapsed := time.Since(started)
	if elapsed > 500*time.Millisecond {
		t.Fatalf("shutdown waited for login instead of cancelling: %v", elapsed)
	}
	opAfter, ok := restarted.runtime.ops.snapshotOperation(op.ID, "session-shutdown")
	if !ok || opAfter.Status == "running" {
		t.Fatalf("shutdown returned with login still running: op=%+v ok=%v", opAfter, ok)
	}
	// Wait beyond the helper's 600ms work window to catch a late background
	// commit from an uncancelled login goroutine.
	time.Sleep(700 * time.Millisecond)
	assertFileBytesEqual(t, profilePath, before)
	infoAfter, _ := os.Stat(profilePath)
	if infoAfter.Mode().Perm() != 0o640 || !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("profile metadata changed: mode=%o before=%v after=%v", infoAfter.Mode().Perm(), infoBefore.ModTime(), infoAfter.ModTime())
	}
	if restarted.runtime.daemon.Running() {
		t.Fatal("daemon started after shutdown")
	}
	if _, err := restarted.runtime.beginWrite(); !errors.Is(err, errServiceShuttingDown) {
		t.Fatalf("write admission after shutdown = %v, want shutting down", err)
	}
	if err := restarted.runtime.startDaemonOwned(); !errors.Is(err, errServiceShuttingDown) {
		t.Fatalf("start daemon after shutdown = %v, want shutting down", err)
	}
	lock, err := AcquireRuntimeLock(env.cfg.Home)
	if err != nil {
		t.Fatalf("runtime lock still held after shutdown: %v", err)
	}
	lock.Release()
}

func TestShutdownOverlapsDaemonRestartWithBoundedBudget(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	startsPath := filepath.Join(env.dir, "starts.log")
	termsPath := filepath.Join(env.dir, "terms.log")
	pidPath := filepath.Join(env.dir, "daemon.pid")
	body := fmt.Sprintf(`START_PPID="$(ps -o ppid= -p $$ | tr -d ' ')"
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  echo start >> %q
  trap 'echo term >> %q; trap "" TERM' TERM
  echo $$ > %q
  # Probe the parent with the shell builtin: an external helper like ps runs
  # in the daemon process group and would be killed by the group SIGTERM,
  # making this fake daemon exit early instead of surviving the TERM wait.
  while :; do
    kill -0 "$START_PPID" 2>/dev/null || exit 1
    sleep 0.05
  done
fi
exit 0
`, startsPath, termsPath, pidPath)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	env.cfg.DaemonStartGrace = 100 * time.Millisecond
	env.cfg.DaemonStopGrace = 1200 * time.Millisecond
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-restart")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":"pat-restart","server_url":%q}`, target.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.startDaemonOwned(); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	pid := registerDaemonBusyLoopCleanup(t, srv.runtime.daemon)
	waitForTestCondition(t, 2*time.Second, "daemon pid", func() bool {
		_, err := os.Stat(pidPath)
		return err == nil
	})
	pidRaw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	recordedPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || recordedPID <= 0 {
		t.Fatalf("pid=%q err=%v", pidRaw, err)
	}
	if recordedPID != pid {
		t.Fatalf("daemon pid file=%d does not match started process=%d", recordedPID, pid)
	}
	restartDone := make(chan error, 1)
	go func() { restartDone <- srv.runtime.restartDaemonOwned() }()
	waitForTestCondition(t, 2*time.Second, "restart stop phase TERM", func() bool {
		_, err := os.Stat(termsPath)
		return err == nil
	})
	started := time.Now()
	srv.Close()
	elapsed := time.Since(started)
	if elapsed > 3*time.Second {
		t.Fatalf("shutdown exceeded bounded budget: %v", elapsed)
	}
	select {
	case restartErr := <-restartDone:
		if restartErr == nil {
			t.Fatal("restart succeeded after shutdown started")
		}
	default:
		t.Fatal("shutdown returned before overlapping restart finished")
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if lines := strings.Count(strings.TrimSpace(string(startsRaw)), "start"); lines != 1 {
		t.Fatalf("daemon started %d times across shutdown overlap: %q", lines, startsRaw)
	}
	if srv.runtime.daemon.Running() {
		t.Fatal("daemon still running after shutdown")
	}
	if err := syscall.Kill(-pid, 0); err != syscall.ESRCH {
		t.Fatalf("daemon process group still exists after shutdown: %v", err)
	}
	lock, err := AcquireRuntimeLock(env.cfg.Home)
	if err != nil {
		t.Fatalf("runtime lock still held after shutdown: %v", err)
	}
	lock.Release()
}

func TestStartDaemonReportsShuttingDownWhenShutdownBeginsDuringStartGrace(t *testing.T) {
	srv, env := startBEnv(t, func(env *testEnv) {
		writeFakeMultica(t, env.cfg.MulticaCLI, `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  trap '' TERM
  while :; do
    sleep 0.05
  done
fi
exit 0`)
		env.cfg.DaemonStartGrace = 150 * time.Millisecond
		env.cfg.DaemonStopGrace = 600 * time.Millisecond
	})
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-start-shutdown")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":"pat-start-shutdown","server_url":%q}`, target.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	originalBeforeStart := srv.runtime.daemon.beforeStart
	srv.runtime.daemon.beforeStart = func() {
		if originalBeforeStart != nil {
			originalBeforeStart()
		}
		srv.runtime.shutting.Store(true)
		close(entered)
	}
	err := srv.runtime.startDaemonOwned()
	if !errors.Is(err, errServiceShuttingDown) {
		t.Fatalf("start during shutdown = %v, want shutting down", err)
	}
	select {
	case <-entered:
	default:
		t.Fatal("daemon start did not reach the start grace window")
	}
	if !srv.runtime.daemon.Running() {
		t.Fatal("daemon was not started before shutdown was observed")
	}
	registerDaemonBusyLoopCleanup(t, srv.runtime.daemon)
	srv.Close()
	if srv.runtime.daemon.Running() {
		t.Fatal("daemon still running after shutdown")
	}
	lock, err := AcquireRuntimeLock(env.cfg.Home)
	if err != nil {
		t.Fatalf("runtime lock still held after shutdown: %v", err)
	}
	lock.Release()
}

func TestShutdownKeepsLockWhenWriteCrossesReservePoint(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-shutdown-write")
	entered := make(chan struct{})
	releaseWrite := make(chan struct{})
	var once sync.Once
	srv.runtime.store.beforeWriteState = func(*State) error {
		once.Do(func() { close(entered) })
		<-releaseWrite
		return nil
	}
	saveDone := make(chan error, 1)
	go func() {
		saveDone <- srv.runtime.saveConnection(SaveConnectionInput{Target: "https://example.test", PAT: "pat-shutdown-write-2"})
	}()
	<-entered
	stderrBefore := env.stderr.String()
	grace := 600 * time.Millisecond
	started := time.Now()
	srv.runtime.shutdown(grace)
	elapsed := time.Since(started)
	close(releaseWrite)
	if err := <-saveDone; err != nil {
		t.Fatalf("blocked write failed after shutdown: %v", err)
	}
	reserve := grace / 3
	writeWait := grace - reserve
	if elapsed < writeWait-100*time.Millisecond {
		t.Fatalf("shutdown returned after %v, before reserve point wait %v", elapsed, writeWait)
	}
	if elapsed > grace+200*time.Millisecond {
		t.Fatalf("shutdown exceeded total budget: %v (grace %v)", elapsed, grace)
	}
	if _, err := AcquireRuntimeLock(env.cfg.Home); !errors.Is(err, ErrRuntimeLockBusy) {
		t.Fatalf("runtime lock released while write was still in flight: %v", err)
	}
	added := strings.TrimPrefix(env.stderr.String(), stderrBefore)
	lines := strings.Split(strings.TrimSpace(added), "\n")
	if len(lines) != 1 || strings.TrimSpace(lines[0]) == "" {
		t.Fatalf("shutdown incomplete stderr lines = %q, want one line", added)
	}
	if strings.Contains(added, "pat-shutdown-write") {
		t.Fatalf("shutdown stderr leaked secret: %q", added)
	}
	if srv.runtime.lock != nil {
		_ = srv.runtime.lock.Release()
		srv.runtime.lock = nil
	}
}

func TestShutdownKeepsLockWhenDaemonGroupCleanupUnconfirmed(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  trap 'exit 0' TERM
  exec sleep 30
fi
exit 0
`
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	env.cfg.DaemonStartGrace = 50 * time.Millisecond
	env.cfg.DaemonStopGrace = 500 * time.Millisecond
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	srv.runtime.daemon.cleanupGroupOverride = func(int, time.Time) error {
		return errors.New("synthetic group cleanup failure")
	}
	target, _ := ParseCredentialTarget("https://example.test")
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	stderrBefore := env.stderr.String()
	srv.Close()
	if _, err := AcquireRuntimeLock(env.cfg.Home); !errors.Is(err, ErrRuntimeLockBusy) {
		t.Fatalf("runtime lock released with daemon stop unconfirmed: %v", err)
	}
	view := srv.runtime.daemon.StatusView()
	if view.Running {
		t.Fatalf("daemon still reports running after failed cleanup: %+v", view)
	}
	if view.Failure == nil || !strings.Contains(view.Detail, "进程组清理") {
		t.Fatalf("status does not show cleanup failure truthfully: %+v", view)
	}
	added := strings.TrimPrefix(env.stderr.String(), stderrBefore)
	lines := strings.Split(strings.TrimSpace(added), "\n")
	const wantStderr = "[web] shutdown incomplete: daemon stop unconfirmed; runtime lock retained until process exit"
	if len(lines) != 1 || lines[0] != wantStderr {
		t.Fatalf("shutdown incomplete stderr = %q, want exactly one %q line", added, wantStderr)
	}
	if strings.Contains(added, "synthetic") {
		t.Fatalf("shutdown stderr leaked cleanup error: %q", added)
	}
	if srv.runtime.lock != nil {
		_ = srv.runtime.lock.Release()
		srv.runtime.lock = nil
	}
	srv.runtime.daemon.cleanupGroupOverride = nil
}

func startFakeStopRunner(t *testing.T, ops processGroupOps) (*DaemonRunner, chan struct{}, chan struct{}) {
	t.Helper()
	env := newTestEnv(t)
	runner := NewDaemonRunner(env.cfg)
	cmd := exec.Command("sleep", "30")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start fake stop process: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
	})
	done := make(chan struct{})
	exited := make(chan struct{})
	runner.mu.Lock()
	runner.cmd = cmd
	runner.pid = cmd.Process.Pid
	runner.done = done
	runner.exited = exited
	runner.groupMarker = "synthetic-marker"
	runner.groupOps = ops
	defaulted := ops.withDefaults()
	identity, identityErr := defaulted.openIdentity(cmd.Process.Pid)
	held := identityErr == nil && identity.pid == cmd.Process.Pid && identity.handle >= 0
	runner.groupLifecycle = newProcessGroupLifecycle(defaulted, identity, held, exited, ops.closeIdentity != nil)
	runner.mu.Unlock()
	return runner, done, exited
}

func TestStopUntilDoesNotSignalNumericGroupAfterExited(t *testing.T) {
	t.Run("exited closed before done", func(t *testing.T) {
		var mu sync.Mutex
		var signals []syscall.Signal
		ops := processGroupOps{
			owned: func(int, string) bool { return true },
			signal: func(_ int, sig syscall.Signal) error {
				mu.Lock()
				signals = append(signals, sig)
				mu.Unlock()
				return nil
			},
		}
		runner, done, exited := startFakeStopRunner(t, ops)
		close(exited)
		result := make(chan error, 1)
		go func() {
			result <- runner.StopUntil(time.Now().Add(time.Second))
		}()
		time.Sleep(30 * time.Millisecond)
		close(done)
		if err := <-result; err != nil {
			t.Fatalf("StopUntil after main exited err=%v, want nil", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(signals) != 0 {
			t.Fatalf("StopUntil sent numeric group signals with exited closed: %v", signals)
		}
	})

	t.Run("TERM wait transitions to reaped", func(t *testing.T) {
		var mu sync.Mutex
		var signals []syscall.Signal
		var postReapSignals []syscall.Signal
		reaped := false
		termSeen := make(chan struct{})
		var termOnce sync.Once
		ops := processGroupOps{
			openIdentity: func(pid int) (processGroupMemberIdentity, error) {
				return processGroupMemberIdentity{pid: pid, handle: 21}, nil
			},
			closeIdentity: func(processGroupMemberIdentity) {},
			owned:         func(int, string) bool { return true },
			signal: func(_ int, sig syscall.Signal) error {
				mu.Lock()
				signals = append(signals, sig)
				if reaped {
					postReapSignals = append(postReapSignals, sig)
				}
				mu.Unlock()
				if sig == syscall.SIGTERM {
					termOnce.Do(func() { close(termSeen) })
				}
				return nil
			},
		}
		runner, done, exited := startFakeStopRunner(t, ops)
		result := make(chan error, 1)
		deadline := time.Now().Add(600 * time.Millisecond)
		go func() {
			result <- runner.StopUntil(deadline)
		}()
		select {
		case <-termSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("StopUntil did not send TERM before the deadline")
		}
		mu.Lock()
		reaped = true
		mu.Unlock()
		close(exited)
		go func() {
			time.Sleep(180 * time.Millisecond)
			close(done)
		}()
		if err := <-result; err != nil {
			t.Fatalf("StopUntil after TERM wait reap err=%v, want nil", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(postReapSignals) != 0 {
			t.Fatalf("StopUntil sent numeric group signals after reap: %v (all=%v)", postReapSignals, signals)
		}
		for _, sig := range signals {
			if sig == syscall.SIGKILL {
				t.Fatalf("StopUntil sent SIGKILL with exited closed: %v", signals)
			}
		}
	})
}

func TestStopUntilPastDeadlineKillsGroupWithoutWaiting(t *testing.T) {
	env := newTestEnv(t)
	pidPath := filepath.Join(env.dir, "daemon.pid")
	script := filepath.Join(env.dir, "fake-multica")
	body := fmt.Sprintf(`START_PPID="$(ps -o ppid= -p $$ | tr -d ' ')"
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  echo $$ > %q
  trap '' TERM
  while :; do
    kill -0 "$START_PPID" 2>/dev/null || exit 1
    sleep 0.05
  done
fi
exit 0
`, pidPath)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	cfg.DaemonStartGrace = 50 * time.Millisecond
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://example.test")
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := registerDaemonBusyLoopCleanup(t, runner)
	waitForTestCondition(t, 2*time.Second, "daemon pid", func() bool {
		_, err := os.Stat(pidPath)
		return err == nil
	})
	pidRaw, _ := os.ReadFile(pidPath)
	recordedPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
	if err != nil || recordedPID <= 0 {
		t.Fatalf("pid=%q err=%v", pidRaw, err)
	}
	if recordedPID != pid {
		t.Fatalf("daemon pid file=%d does not match started process=%d", recordedPID, pid)
	}
	started := time.Now()
	err = runner.StopUntil(time.Now().Add(-time.Millisecond))
	elapsed := time.Since(started)
	// On Linux the pidfd exit notification can win the lifecycle lock right
	// after SIGKILL, legitimately turning the timeout sentinel into the
	// unconfirmed-cleanup sentinel. Keep both valid while still requiring the
	// immediate return and the process group's disappearance below.
	if !errors.Is(err, ErrDaemonStopTimeout) && !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("stop past deadline err=%v, want ErrDaemonStopTimeout or ErrDaemonGroupUnconfirmed", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("stop past deadline waited instead of killing immediately: %v", elapsed)
	}
	waitForTestCondition(t, 2*time.Second, "daemon process group killed", func() bool {
		return errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH)
	})
}

func TestDaemonRunnerRetainsFailedCleanupAndBlocksNextGeneration(t *testing.T) {
	env := newTestEnv(t)
	startsPath := filepath.Join(env.dir, "starts.log")
	script := filepath.Join(env.dir, "fake-multica")
	body := fmt.Sprintf(`if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  echo start >> %q
  trap 'exit 0' TERM
  exec sleep 30
fi
exit 0
`, startsPath)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	cfg.DaemonStartGrace = 50 * time.Millisecond
	cfg.DaemonStopGrace = 500 * time.Millisecond
	runner := NewDaemonRunner(cfg)
	target, _ := ParseCredentialTarget("https://example.test")
	cleanupCalls := 0
	runner.cleanupGroupOverride = func(int, time.Time) error {
		cleanupCalls++
		return errors.New("synthetic injected cleanup failure")
	}
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitForTestCondition(t, 2*time.Second, "first daemon start", func() bool {
		raw, err := os.ReadFile(startsPath)
		return err == nil && strings.Count(string(raw), "start") == 1
	})
	if err := runner.Stop(time.Second); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("stop cleanup failure err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if cleanupCalls != 1 {
		t.Fatalf("cleanup calls after stop = %d, want 1", cleanupCalls)
	}
	if !runner.RetainedCleanup() || !runner.NeedsStop() {
		t.Fatalf("runner did not retain failed generation: retained=%v needsStop=%v", runner.RetainedCleanup(), runner.NeedsStop())
	}
	if err := runner.Stop(time.Second); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("second stop cleanup failure err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if cleanupCalls != 2 {
		t.Fatalf("second stop did not recheck retained group: calls=%d, want 2", cleanupCalls)
	}
	if err := runner.StopUntil(time.Now().Add(500 * time.Millisecond)); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("StopUntil retained cleanup failure err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if cleanupCalls != 3 {
		t.Fatalf("StopUntil did not recheck retained group: calls=%d, want 3", cleanupCalls)
	}
	view := runner.StatusView()
	if view.Running || view.Failure == nil || !strings.Contains(view.Detail, "进程组清理") {
		t.Fatalf("active stop cleanup failure not shown truthfully: %+v", view)
	}
	startErr := runner.Start(ConnectionModeTakeover, target, "fp")
	if startErr == nil || !errors.Is(startErr, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("next generation start err=%v, want ErrDaemonGroupUnconfirmed", startErr)
	}
	if !strings.Contains(startErr.Error(), "上一代 daemon 进程组") {
		t.Fatalf("next generation refusal lacks explicit reason: %v", startErr)
	}
	if cleanupCalls != 4 {
		t.Fatalf("Start did not retry cleanup: calls=%d, want 4", cleanupCalls)
	}
	startsRaw, _ := os.ReadFile(startsPath)
	if count := strings.Count(string(startsRaw), "start"); count != 1 {
		t.Fatalf("next generation started despite retained group: starts=%d raw=%q", count, startsRaw)
	}
	// The retained group has now exited: a stop rechecks and clears retention.
	runner.cleanupGroupOverride = nil
	if err := runner.Stop(time.Second); err != nil {
		t.Fatalf("stop after retained group exited: %v", err)
	}
	if runner.RetainedCleanup() || runner.NeedsStop() || runner.Running() {
		t.Fatalf("retained generation not cleared after confirmed cleanup: retained=%v needsStop=%v running=%v", runner.RetainedCleanup(), runner.NeedsStop(), runner.Running())
	}
	if view := runner.StatusView(); view.Running || view.Failure != nil || view.State != "stopped" {
		t.Fatalf("status not back to normal stopped after cleanup confirmation: %+v", view)
	}
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start after successful cleanup retry: %v", err)
	}
	waitForTestCondition(t, 2*time.Second, "second daemon start", func() bool {
		raw, err := os.ReadFile(startsPath)
		return err == nil && strings.Count(string(raw), "start") == 2
	})
	if !runner.Running() {
		t.Fatal("second generation not running after cleanup retry succeeded")
	}
	if err := runner.Stop(time.Second); err != nil {
		t.Fatalf("stop second generation: %v", err)
	}
}

func TestRetainedDaemonCleanupBlocksStopAndLoginUntilConfirmed(t *testing.T) {
	env := newTestEnv(t)
	startsPath := filepath.Join(env.dir, "starts.log")
	loginMarker := filepath.Join(env.dir, "login-invoked")
	script := filepath.Join(env.dir, "fake-multica")
	body := fmt.Sprintf(`if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  echo start >> %q
  trap 'exit 0' TERM
  exec sleep 30
fi
if [ "$3" = "login" ]; then
  echo login >> %q
fi
exit 0
`, startsPath, loginMarker)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	env.cfg.DaemonStartGrace = 50 * time.Millisecond
	env.cfg.DaemonStopGrace = 500 * time.Millisecond
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-retained-stop")
	cleanupErr := func(int, time.Time) error {
		return errors.New("synthetic injected cleanup failure")
	}
	srv.runtime.daemon.cleanupGroupOverride = cleanupErr
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	if err := srv.runtime.stopDaemonOwned(); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("first stop err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if !srv.runtime.daemon.RetainedCleanup() {
		t.Fatal("failed cleanup did not retain daemon generation")
	}
	session, csrf := newBAPISession(t, srv)
	code, prepare := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop/prepare", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("stop prepare status=%d body=%v", code, prepare)
	}
	impact, _ := prepare["impact"].(string)
	if !strings.Contains(impact, "复核残留进程组") || strings.Contains(impact, "不会执行其他操作") {
		t.Fatalf("retained stop prepare impact=%q, want process-group recheck wording", impact)
	}
	token, _ := prepare["confirm_token"].(string)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop", map[string]any{"confirm_token": token})
	if code != http.StatusConflict {
		t.Fatalf("retained stop status=%d body=%v, want 409", code, payload)
	}
	// Main process exited and process group is now confirmed gone: stop clears retention.
	srv.runtime.daemon.cleanupGroupOverride = nil
	code, prepare = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop/prepare", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("second stop prepare status=%d body=%v", code, prepare)
	}
	token, _ = prepare["confirm_token"].(string)
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("confirmed stop status=%d body=%v, want 200", code, payload)
	}
	if srv.runtime.daemon.NeedsStop() || srv.runtime.daemon.RetainedCleanup() {
		t.Fatal("confirmed stop did not clear retained generation")
	}
	daemonView, _ := payload["daemon"].(map[string]any)
	if daemonView["state"] != "stopped" || daemonView["running"] != false || daemonView["failure"] != nil {
		t.Fatalf("confirmed stop page daemon view=%v, want normal stopped", daemonView)
	}

	// runLogin's interrupt-daemon condition must also cover a retained generation.
	srv.runtime.daemon.cleanupGroupOverride = cleanupErr
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start second daemon: %v", err)
	}
	if err := srv.runtime.stopDaemonOwned(); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("second retained stop err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	release, err := srv.runtime.beginWrite()
	if err != nil {
		t.Fatalf("beginWrite: %v", err)
	}
	op, err := srv.runtime.ops.StartLoginOwned("session-retained", true, false, release)
	if err != nil {
		release()
		t.Fatalf("StartLoginOwned: %v", err)
	}
	waitForTestCondition(t, 2*time.Second, "retained daemon login terminal", func() bool {
		current, ok := srv.runtime.ops.snapshotOperation(op.ID, "session-retained")
		return ok && current.Status != "running"
	})
	current, _ := srv.runtime.ops.snapshotOperation(op.ID, "session-retained")
	if current.Status != "failed" || len(current.Steps) != 3 {
		t.Fatalf("login with retained daemon operation = %+v", current)
	}
	if current.Steps[0].Status != "failed" || current.Steps[0].Failure == nil ||
		!strings.Contains(current.Steps[0].Failure.Reason, "中断 daemon 失败") {
		t.Fatalf("step 1 = %+v, want daemon interruption failure", current.Steps[0])
	}
	if current.Steps[1].Status != "skipped" || current.Steps[2].Status != "skipped" {
		t.Fatalf("steps after retained daemon interruption failure = %+v", current.Steps)
	}
	if _, statErr := os.Stat(loginMarker); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("login ran despite retained daemon stop failure: %v", statErr)
	}
	srv.runtime.daemon.cleanupGroupOverride = nil
	if err := srv.runtime.daemon.Stop(time.Second); err != nil {
		t.Fatalf("final retained daemon cleanup: %v", err)
	}
}

func TestLoginInterruptDaemonStopFailureAbortsWithoutProfileOrCLI(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	loginMarker := filepath.Join(env.dir, "login-invoked")
	body := fmt.Sprintf(`if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then exec sleep 30; fi
echo invoked >> %q
exec sleep 30
`, loginMarker)
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	env.cfg.DaemonStartGrace = 50 * time.Millisecond
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-stopfail")
	profilePath, original := originalProfile(t, env, target)
	infoBefore, _ := os.Stat(profilePath)
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	if !srv.runtime.daemon.Running() {
		t.Fatal("precondition: daemon not running")
	}
	srv.runtime.stopDaemonOverride = func(context.Context, time.Duration) error {
		return errors.New("synthetic stop failure")
	}
	release, err := srv.runtime.beginWrite()
	if err != nil {
		t.Fatal(err)
	}
	op, err := srv.runtime.ops.StartLoginOwned("session-stopfail", true, false, release)
	if err != nil {
		release()
		t.Fatalf("StartLoginOwned: %v", err)
	}
	waitForTestCondition(t, 2*time.Second, "login operation terminal", func() bool {
		current, ok := srv.runtime.ops.snapshotOperation(op.ID, "session-stopfail")
		return ok && current.Status != "running"
	})
	srv.runtime.stopDaemonOverride = nil
	current, _ := srv.runtime.ops.snapshotOperation(op.ID, "session-stopfail")
	if current.Status != "failed" || len(current.Steps) != 3 {
		t.Fatalf("operation = %+v", current)
	}
	if current.Steps[0].Status != "failed" || current.Steps[0].Failure == nil ||
		!strings.Contains(current.Steps[0].Failure.Reason, "中断 daemon 失败，未执行登录，profile 未修改。") {
		t.Fatalf("step 1 = %+v", current.Steps[0])
	}
	if current.Steps[1].Status != "skipped" || current.Steps[2].Status != "skipped" {
		t.Fatalf("steps after interruption failure = %+v", current.Steps)
	}
	if _, err := os.Stat(loginMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("login CLI was invoked despite daemon stop failure: %v", err)
	}
	assertFileBytesEqual(t, profilePath, original)
	infoAfter, _ := os.Stat(profilePath)
	if infoAfter.Mode().Perm() != 0o640 || !infoAfter.ModTime().Equal(infoBefore.ModTime()) {
		t.Fatalf("profile metadata changed: mode=%o before=%v after=%v", infoAfter.Mode().Perm(), infoBefore.ModTime(), infoAfter.ModTime())
	}
	if !srv.runtime.daemon.Running() {
		t.Fatal("daemon unexpectedly stopped after synthetic stop failure")
	}
}

func TestServeWithContextPortBusyReleasesLockAndCancelsStartupAuto(t *testing.T) {
	env := newTestEnv(t)
	_, target, stopListener := fakeMulticaWrapper(t, env, "tunnel-sleep")
	defer stopListener()
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer occupied.Close()
	env.cfg.ListenAddr = occupied.Addr().String()
	env.cfg.ServerURL = target.String()
	env.cfg.Env = func(key string) string {
		if key == "MULTICA_TOKEN" {
			return "inherited-secret"
		}
		return ""
	}
	env.cfg.LoginTimeout = 5 * time.Second
	env.cfg.DaemonStopGrace = time.Second
	env.cfg.DaemonStartGrace = 50 * time.Millisecond
	started := time.Now()
	code := serveWithContext(context.Background(), env.cfg)
	elapsed := time.Since(started)
	if code != 1 {
		t.Fatalf("serveWithContext port busy code = %d, want 1; stderr=%s", code, env.stderr.String())
	}
	if elapsed > time.Second {
		t.Fatalf("serveWithContext port busy took %v", elapsed)
	}
	if !strings.Contains(env.stderr.String(), "admin server error") {
		t.Fatalf("missing admin server error log: %q", env.stderr.String())
	}
	// Wait beyond the helper's 600ms work window: an uncancelled startup login
	// would merge the real profile and update state after serve returned.
	time.Sleep(800 * time.Millisecond)
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	if _, err := os.Stat(profilePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("startup auto login committed profile after serve returned: %v", err)
	}
	snapshot, err := NewStore(env.cfg.StateFile, env.cfg.MasterKeyFile, env.cfg.Now).Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Connections.Multica.Effective != nil || (snapshot.LastLogin != nil && snapshot.LastLogin.Status == "成功") {
		t.Fatalf("startup auto committed state after serve returned: effective=%+v last=%+v", snapshot.Connections.Multica.Effective, snapshot.LastLogin)
	}
	lock, err := AcquireRuntimeLock(env.cfg.Home)
	if err != nil {
		t.Fatalf("runtime lock still held after port-busy exit: %v", err)
	}
	lock.Release()
}

func TestOverviewLoginFailureNoticeScopedToCurrentSavedCredentialVersion(t *testing.T) {
	srv, _ := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-v1")
	if err := srv.runtime.store.PutLastLogin(&ResultSummary{
		At: "2026-12-23T08:30:00Z", Status: "失败", Detail: "旧版本登录失败", CredentialVersion: 1,
	}); err != nil {
		t.Fatal(err)
	}
	saveTestConnection(t, srv, "https://example.test", "pat-v2")
	view := srv.runtime.pageView()
	if view.Saved.CredentialVersion != 2 || view.Status.State != MulticaStateNeedLogin {
		t.Fatalf("saved=%+v status=%+v", view.Saved, view.Status)
	}
	if view.LastLogin == nil || view.LastLogin.CredentialVersion != 1 {
		t.Fatalf("last login = %+v", view.LastLogin)
	}
	if notice := overviewNoticeFor(view); notice == nil || notice.Priority != "待登录" {
		t.Fatalf("old failure masked new saved pending login: notice=%+v", notice)
	}
	if currentLastLoginFailure(view) != nil {
		t.Fatal("old-version failure was classified as current")
	}
	if err := srv.runtime.store.PutLastLogin(&ResultSummary{
		At: "2026-12-23T08:31:00Z", Status: "失败", Detail: "当前版本登录失败", CredentialVersion: 2,
	}); err != nil {
		t.Fatal(err)
	}
	view = srv.runtime.pageView()
	if notice := overviewNoticeFor(view); notice == nil || notice.Priority != "登录或 daemon 异常" {
		t.Fatalf("current-version failure notice = %+v", notice)
	}
	if currentLastLoginFailure(MulticaPageView{LastLogin: &ResultSummary{Status: "失败", CredentialVersion: 1}}) != nil {
		t.Fatal("failure without saved connection but with nonzero version should be ignored")
	}
	if currentLastLoginFailure(MulticaPageView{LastLogin: &ResultSummary{Status: "失败"}}) == nil {
		t.Fatal("legacy failure without version and without saved connection should apply")
	}
}

func assertFileBytesEqual(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s changed:\n got %q\nwant %q", path, got, want)
	}
}

func countMulticaPATCredentials(state State) int {
	count := 0
	for _, envelope := range state.Credentials {
		if envelope.Service == ServiceMultica && envelope.Field == "pat" {
			count++
		}
	}
	return count
}

// Ensure sync package is used when adding concurrent tests later in this file.
var _ sync.Mutex

func TestLoginConfirmTokenRejectsOtherSessionAddressChangeAndNewDaemon(t *testing.T) {
	t.Run("address change", func(t *testing.T) {
		loginMarker := filepath.Join(t.TempDir(), "login-invoked")
		script := filepath.Join(t.TempDir(), "fake-multica")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nif [ \"$3\" = \"login\" ]; then echo invoked >> "+loginMarker+"; fi\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		srv, _ := startBEnv(t, func(env *testEnv) { env.cfg.MulticaCLI = script })
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-old")
		sessionA, csrfA := newBAPISession(t, srv)
		sessionB, csrfB := newBAPISession(t, srv)

		code, confirm := apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/login/confirm", map[string]any{"interrupt_daemon": false, "only_step1": true})
		if code != http.StatusOK {
			t.Fatalf("login confirm status=%d body=%v", code, confirm)
		}
		preview, _ := confirm["preview"].(map[string]any)
		if preview["target"] != target.String() {
			t.Fatalf("preview target=%v want %s", preview["target"], target.String())
		}
		token, _ := confirm["confirm_token"].(string)
		if token == "" {
			t.Fatal("login confirm missing token")
		}
		code, saved := apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/connection/save", map[string]any{"target": "https://other.example", "pat": "pat-new"})
		if code != http.StatusOK {
			t.Fatalf("session B address change status=%d body=%v", code, saved)
		}
		code, payload := apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/login", map[string]any{"confirm_token": token, "interrupt_daemon": false, "only_step1": true})
		if code != http.StatusConflict {
			t.Fatalf("stale login start status=%d body=%v, want 409", code, payload)
		}
		if payload["error"] != "连接或 daemon 状态已变化，请重新确认。" {
			t.Fatalf("stale login start error=%v", payload["error"])
		}
		if _, err := os.Stat(loginMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale login token invoked CLI: %v", err)
		}
	})

	t.Run("new daemon instance", func(t *testing.T) {
		loginMarker := filepath.Join(t.TempDir(), "login-invoked")
		script := filepath.Join(t.TempDir(), "fake-multica")
		body := "#!/bin/sh\n" +
			"if [ \"$3\" = \"daemon\" ] && [ \"$4\" = \"start\" ]; then exec sleep 30; fi\n" +
			"if [ \"$3\" = \"login\" ]; then echo invoked >> " + loginMarker + "; fi\n" +
			"exit 0\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		srv, _ := startBEnv(t, func(env *testEnv) {
			env.cfg.MulticaCLI = script
			env.cfg.DaemonStartGrace = 50 * time.Millisecond
		})
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-old")
		session, csrf := newBAPISession(t, srv)
		code, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/login/confirm", map[string]any{"interrupt_daemon": false, "only_step1": true})
		if code != http.StatusOK {
			t.Fatalf("login confirm status=%d body=%v", code, confirm)
		}
		preview, _ := confirm["preview"].(map[string]any)
		if preview["daemon_running"] != false {
			t.Fatalf("preview daemon state=%v want false", preview["daemon_running"])
		}
		token, _ := confirm["confirm_token"].(string)
		if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "other-session"); err != nil {
			t.Fatalf("start daemon: %v", err)
		}
		if !srv.runtime.daemon.Running() {
			t.Fatal("daemon not running after start")
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/login", map[string]any{"confirm_token": token, "interrupt_daemon": false, "only_step1": true})
		if code != http.StatusConflict {
			t.Fatalf("stale login start status=%d body=%v, want 409", code, payload)
		}
		if payload["error"] != "连接或 daemon 状态已变化，请重新确认。" {
			t.Fatalf("stale login start error=%v", payload["error"])
		}
		if _, err := os.Stat(loginMarker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("stale login token invoked CLI: %v", err)
		}
	})
}

func TestConfirmCancelAPIReportsExpiredAndFailedSeparately(t *testing.T) {
	srv, env := startBEnv(t, nil)
	session, csrf := newBAPISession(t, srv)
	binding := ConfirmBinding{SessionID: session.Value, Action: "login", Payload: "i=false;s=false", Mode: ConnectionModeInherited}

	activeToken, err := srv.confirm.Issue(binding)
	if err != nil {
		t.Fatal(err)
	}
	code, cancelled := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/confirm/cancel", map[string]any{"confirm_token": activeToken})
	if code != http.StatusOK || cancelled["cancelled"] != true || cancelled["status"] != "cancelled" {
		t.Fatalf("active cancel status=%d body=%v", code, cancelled)
	}

	expiredToken, err := srv.confirm.Issue(binding)
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(confirmTokenTTL + time.Second)
	code, expired := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/confirm/cancel", map[string]any{"confirm_token": expiredToken})
	if code != http.StatusOK || expired["cancelled"] != false || expired["expired"] != true || expired["status"] != "expired" {
		t.Fatalf("expired cancel status=%d body=%v", code, expired)
	}

	code, failed := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/confirm/cancel", map[string]any{"confirm_token": "not-a-token"})
	if code != http.StatusOK || failed["cancelled"] != false || failed["expired"] != false || failed["status"] != "failed" {
		t.Fatalf("failed cancel status=%d body=%v", code, failed)
	}

	expiredExecute, err := srv.confirm.Issue(binding)
	if err != nil {
		t.Fatal(err)
	}
	env.clock.Advance(confirmTokenTTL + time.Second)
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/login", map[string]any{"confirm_token": expiredExecute, "interrupt_daemon": false, "only_step1": true})
	if code != http.StatusForbidden || payload["error"] != "确认已失效，请重新发起并确认。" {
		t.Fatalf("expired execute status=%d body=%v, want 403 exact invalid token", code, payload)
	}
}

func TestCrossSessionConfirmTokenRejectedWithoutConsuming(t *testing.T) {
	loginMarker := filepath.Join(t.TempDir(), "login-invoked")
	script := filepath.Join(t.TempDir(), "fake-multica")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nif [ \"$3\" = \"login\" ]; then echo invoked >> "+loginMarker+"; fi\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, _ := startBEnv(t, func(env *testEnv) { env.cfg.MulticaCLI = script })
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-old")
	sessionA, csrfA := newBAPISession(t, srv)
	sessionB, csrfB := newBAPISession(t, srv)

	code, confirm := apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/login/confirm", map[string]any{"interrupt_daemon": false, "only_step1": true})
	if code != http.StatusOK {
		t.Fatalf("login confirm status=%d body=%v", code, confirm)
	}
	token, _ := confirm["confirm_token"].(string)
	if token == "" {
		t.Fatal("login confirm missing token")
	}
	// Session B submits session A's token: invalid binding must not consume it.
	code, payload := apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/login", map[string]any{"confirm_token": token, "interrupt_daemon": false, "only_step1": true})
	if code != http.StatusForbidden || payload["error"] != "确认已失效，请重新发起并确认。" {
		t.Fatalf("cross-session login token status=%d body=%v, want 403 invalid", code, payload)
	}
	if _, err := os.Stat(loginMarker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cross-session token invoked CLI: %v", err)
	}
	// The original session can still use the unconsumed token.
	code, started := apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/login", map[string]any{"confirm_token": token, "interrupt_daemon": false, "only_step1": true})
	if code != http.StatusAccepted || started["operation_id"] == "" {
		t.Fatalf("original session token status=%d body=%v, want 202", code, started)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(loginMarker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("original session login did not invoke CLI after cross-session rejection")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWorkspaceChangeRequiresOneTimeTokenAndRejectsOtherSessionChange(t *testing.T) {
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
	if err := os.WriteFile(listPath, []byte(`{"workspaces":[{"id":"w1","slug":"alpha"},{"id":"w2","slug":"beta"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, env := startBEnv(t, func(env *testEnv) { env.cfg.MulticaCLI = script })
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-ws")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
	if err := os.WriteFile(profilePath, []byte(fmt.Sprintf(`{"token":"pat-ws","server_url":%q}`, target.String())), 0o600); err != nil {
		t.Fatal(err)
	}
	sessionA, csrfA := newBAPISession(t, srv)
	sessionB, csrfB := newBAPISession(t, srv)
	code, queried := apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/workspaces/query", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("workspace query status=%d body=%v", code, queried)
	}
	code, preview := apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/workspaces/preview", map[string]any{"workspace": "beta"})
	if code != http.StatusOK {
		t.Fatalf("workspace preview status=%d body=%v", code, preview)
	}
	tokenA, _ := preview["confirm_token"].(string)
	if tokenA == "" || preview["new"] != "beta" {
		t.Fatalf("workspace preview body=%v", preview)
	}
	// Manual change without a confirmation token is rejected and writes nothing.
	code, payload := apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/workspaces/change", map[string]any{"workspace": "beta"})
	if code != http.StatusForbidden {
		t.Fatalf("change without token status=%d body=%v, want 403", code, payload)
	}
	// A token issued for beta cannot authorize a different workspace.
	code, payload = apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/workspaces/change", map[string]any{"workspace": "alpha", "confirm_token": tokenA})
	if code != http.StatusForbidden {
		t.Fatalf("change with wrong workspace status=%d body=%v, want 403", code, payload)
	}
	if _, err := os.Stat(switchLog); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected change invoked switch: %v", err)
	}
	// Session B legitimately changes the workspace after A displayed its preview.
	code, previewB := apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/workspaces/preview", map[string]any{"workspace": "alpha"})
	if code != http.StatusOK {
		t.Fatalf("session B preview status=%d body=%v", code, previewB)
	}
	tokenB, _ := previewB["confirm_token"].(string)
	code, changed := apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/workspaces/change", map[string]any{"workspace": "alpha", "confirm_token": tokenB})
	if code != http.StatusOK {
		t.Fatalf("session B change status=%d body=%v", code, changed)
	}
	if workspaces, ok := changed["workspaces"].(map[string]any); !ok || workspaces["message"] != "默认工作区已更新为 alpha" {
		t.Fatalf("unset workspace change message = %v, want 默认工作区已更新为 alpha", changed["workspaces"])
	}
	// A's token is now stale and must not overwrite B's confirmed workspace.
	code, payload = apiJSONCall(t, srv, sessionA, csrfA, http.MethodPost, "/api/multica/workspaces/change", map[string]any{"workspace": "beta", "confirm_token": tokenA})
	if code != http.StatusConflict {
		t.Fatalf("stale workspace change status=%d body=%v, want 409", code, payload)
	}
	// Replaying B's consumed token is invalid and writes nothing.
	code, payload = apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/workspaces/change", map[string]any{"workspace": "alpha", "confirm_token": tokenB})
	if code != http.StatusForbidden {
		t.Fatalf("replayed workspace token status=%d body=%v, want 403", code, payload)
	}
	raw, _ := os.ReadFile(switchLog)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 || lines[0] != "alpha|"+target.String() {
		t.Fatalf("switch log = %q, want only session B alpha", raw)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Runtime.Workspace == nil || snapshot.Runtime.Workspace.Value != "alpha" {
		t.Fatalf("workspace selection = %+v, want alpha", snapshot.Runtime.Workspace)
	}
	// A later change from a set default keeps the existing old -> new wording.
	code, previewBeta := apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/workspaces/preview", map[string]any{"workspace": "beta"})
	if code != http.StatusOK || previewBeta["old"] != "alpha" || previewBeta["new"] != "beta" {
		t.Fatalf("preview beta status=%d body=%v", code, previewBeta)
	}
	tokenBeta, _ := previewBeta["confirm_token"].(string)
	code, changed = apiJSONCall(t, srv, sessionB, csrfB, http.MethodPost, "/api/multica/workspaces/change", map[string]any{"workspace": "beta", "confirm_token": tokenBeta})
	if code != http.StatusOK {
		t.Fatalf("change beta status=%d body=%v", code, changed)
	}
	if workspaces, ok := changed["workspaces"].(map[string]any); !ok || workspaces["message"] != "默认工作区已更新：alpha → beta" {
		t.Fatalf("existing workspace change message = %v, want 默认工作区已更新：alpha → beta", changed["workspaces"])
	}
}

func TestClearAndRestoreConfirmTokensRejectDaemonAndRevisionChanges(t *testing.T) {
	script := filepath.Join(t.TempDir(), "fake-multica")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.MulticaCLI = script
		env.cfg.DaemonStartGrace = 50 * time.Millisecond
	})
	session, csrf := newBAPISession(t, srv)
	code, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/clear/confirm", map[string]any{"remove_profile_login": false})
	if code != http.StatusOK {
		t.Fatalf("clear confirm status=%d body=%v", code, confirm)
	}
	clearToken, _ := confirm["confirm_token"].(string)
	target, _ := ParseCredentialTarget("https://example.test")
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "other-session"); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/clear", map[string]any{"confirm_token": clearToken, "remove_profile_login": false})
	if code != http.StatusConflict {
		t.Fatalf("stale clear status=%d body=%v, want 409", code, payload)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Mode == ConnectionModeDisabled {
		t.Fatal("stale clear disabled connection")
	}
	code, restore := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/restore/confirm", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("restore confirm status=%d body=%v", code, restore)
	}
	restoreToken, _ := restore["confirm_token"].(string)
	if err := srv.runtime.store.Update(func(st *State) error {
		st.LastSync = &ResultSummary{At: "now", Status: "synthetic"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	code, payload = apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/restore", map[string]any{"confirm_token": restoreToken})
	if code != http.StatusConflict {
		t.Fatalf("stale restore status=%d body=%v, want 409", code, payload)
	}
}

func TestFrontendConfirmTokensAreRequestedAtDisplayAndReconfirmed(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, want := range []string{
		"showLoginConfirm(flow, again.data.preview || {}, again.data.confirm_token, true, onlyStep1);",
		"showClearConfirm(flow, again.data.preview || {}, again.data.confirm_token, true, false);",
		"postJSON(\"/api/multica/connection/clear/confirm\", { remove_profile_login: false })",
		"postJSON(\"/api/multica/connection/restore/confirm\", {}).then(function (confirmRes) {",
		"postJSON(\"/api/multica/workspaces/change\", { workspace: value, confirm_token: token })",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing display-time token behavior %q", want)
		}
	}
	for _, forbidden := range []string{
		"startLoginWithToken(again.data.confirm_token",
		"postJSON(\"/api/multica/workspaces/change\", { workspace: value })",
	} {
		if strings.Contains(script, forbidden) {
			t.Errorf("app.js still executes a token without re-displaying confirmation %q", forbidden)
		}
	}
}

func TestFrontendOperationPollingHandles404AndRetryLimit(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, want := range []string{
		`if (res.status === 404) {`,
		`showBox(actionStatus, "操作已失效");`,
		"stopWithConnectionError",
		"已保留当前显示的结果",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing operation polling behavior %q", want)
		}
	}
	start := strings.Index(script, "function pollOperation(")
	end := strings.Index(script[start:], "\n    }")
	body := script[start:]
	if end > 0 {
		body = script[start : start+end]
	}
	notFound := strings.Index(body, "res.status === 404")
	render := strings.Index(body, "renderOperation(op)")
	if notFound < 0 || render < 0 || notFound > render {
		t.Errorf("pollOperation must stop on 404 before rendering the response body")
	}
}

func TestFrontendOperationPollingValidatesPayloadBeforeRendering(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, want := range []string{
		`var validatedOperationStatuses = ["running", "success", "failed", "conflict"];`,
		`function isValidOperation(op, expectedId) {`,
		`if (!isValidOperation(op, id)) {`,
		`if (!isTerminalOperationStatus(op.status)) {`,
		`throw responseUnreadableError();`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing operation payload validation %q", want)
		}
	}
	start := strings.Index(script, "function pollOperation(")
	end := strings.Index(script[start:], "\n    }")
	body := script[start:]
	if end > 0 {
		body = script[start : start+end]
	}
	validate := strings.Index(body, "if (!isValidOperation(op, id))")
	render := strings.Index(body, "renderOperation(op)")
	terminal := strings.Index(body, "if (!isTerminalOperationStatus(op.status))")
	done := strings.Index(body, "done=1")
	if validate < 0 || render < 0 || validate > render {
		t.Errorf("pollOperation must validate the operation payload before rendering")
	}
	if terminal < 0 || done < 0 || terminal > done {
		t.Errorf("pollOperation must only mark done for validated terminal statuses")
	}
}

func TestFrontendGetJSONHasPerRequestTimeout(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, want := range []string{
		"var GET_TIMEOUT_MS = 10000;",
		"function getJSON(path, timeoutMs) {",
		"timeoutError.requestTimedOut = true;",
		"controller.abort();",
		"window.clearTimeout(timer);",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing getJSON per-request timeout behavior %q", want)
		}
	}
	start := strings.Index(script, "function getJSON(")
	end := strings.Index(script[start:], "\n    }")
	body := script[start:]
	if end > 0 {
		body = script[start : start+end]
	}
	timer := strings.Index(body, "window.setTimeout(function () {")
	abort := strings.Index(body, "controller.abort();")
	clear := strings.Index(body, "window.clearTimeout(timer);")
	if timer < 0 || abort < 0 || clear < 0 || timer > abort {
		t.Errorf("getJSON must arm a timeout that aborts and settles the request")
	}
	if fetchCall := strings.Index(body, "fetch(path, options)"); fetchCall < 0 || abort > fetchCall {
		t.Errorf("getJSON must configure the request before starting fetch")
	}
}

func TestFrontendConnectionPreviewTracksCurrentInput(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, want := range []string{
		`targetInput.addEventListener("input", schedulePreview);`,
		"targetInput.value !== requestedTarget",
		"previewRequestSeq",
		`if (!targetInput.value) {`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("app.js missing current-input preview behavior %q", want)
		}
	}
}

func TestFrontendWorkspaceQueryFailureDoesNotAutoReload(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("static", "app.js"))
	if err != nil {
		t.Fatal(err)
	}
	script := string(raw)
	for _, marker := range []string{
		`showBox(workspaceError, (res.data.failure.class || "") + "：" + (res.data.failure.reason || "") + " " + (res.data.failure.next_step || ""));`,
		`showBox(actionError, (res.data.failure.class || "") + "：" + (res.data.failure.reason || "") + " " + (res.data.failure.next_step || ""));`,
	} {
		idx := strings.Index(script, marker)
		if idx < 0 {
			t.Fatalf("app.js missing failure display marker %q", marker)
		}
		rest := script[idx+len(marker):]
		reload := strings.Index(rest, "window.location.reload()")
		if reload < 0 {
			t.Fatalf("app.js missing success reload after %q", marker)
		}
		if ret := strings.Index(rest[:reload], "return;"); ret < 0 {
			t.Fatalf("app.js auto-reloads workspace failure after %q", marker)
		}
	}
}

func TestBeginWriteRechecksWritabilityAfterAcquiringOpMu(t *testing.T) {
	t.Run("concurrent recovery switch", func(t *testing.T) {
		srv, _ := startBEnv(t, nil)
		srv.runtime.beforeWriteLock = func() {
			srv.runtime.setRecovery(ErrRuntimeStateMismatch)
		}
		if _, err := srv.runtime.beginWrite(); !errors.Is(err, ErrRuntimeStateMismatch) {
			t.Fatalf("beginWrite crossing recovery err=%v, want ErrRuntimeStateMismatch", err)
		}
		srv.runtime.beforeWriteLock = nil
		srv.runtime.setRecovery(nil)
		release, err := srv.runtime.beginWrite()
		if err != nil {
			t.Fatalf("write lock was not released after failed recheck: %v", err)
		}
		release()
	})
	t.Run("pending journal appears after precheck", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		paths := RuntimeContractForHome(env.cfg.Home)
		srv.runtime.beforeWriteLock = func() {
			pending := RuntimeModePending{
				Version: RuntimeModePendingVersion, Service: ServiceMultica,
				BaselineRevision: 1, TargetRevision: 2,
				Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
				DeleteCredentials: true,
			}
			if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
				t.Errorf("write pending hook: %v", err)
			}
		}
		if _, err := srv.runtime.beginWrite(); !errors.Is(err, ErrRuntimeTransitionPending) {
			t.Fatalf("beginWrite crossing pending err=%v, want ErrRuntimeTransitionPending", err)
		}
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeTransitionPending) {
			t.Fatalf("online pending recovery err=%v, want ErrRuntimeTransitionPending", srv.runtime.recoveryErr())
		}
		srv.runtime.beforeWriteLock = nil
		if err := os.Remove(paths.Pending); err != nil {
			t.Fatal(err)
		}
		srv.runtime.setRecovery(nil)
		release, err := srv.runtime.beginWrite()
		if err != nil {
			t.Fatalf("write lock was not released after pending recheck: %v", err)
		}
		release()
	})
}

func TestPendingJournalBlocksAllWriteEntryPointsWithoutWrites(t *testing.T) {
	calls := []struct {
		path string
		body any
	}{
		{"/api/multica/connection/save", map[string]any{"target": "https://other.example", "pat": "pat-new"}},
		{"/api/multica/workspaces/query", map[string]any{}},
		{"/api/multica/workspaces/change", map[string]any{"workspace": "alpha"}},
		{"/api/multica/connection/clear", map[string]any{"confirm_token": "x"}},
		{"/api/multica/connection/restore", map[string]any{"confirm_token": "x"}},
		{"/api/multica/connection/cleanup/retry", map[string]any{}},
		{"/api/multica/login", map[string]any{"confirm_token": "x"}},
		{"/api/multica/daemon/start", map[string]any{}},
		{"/api/multica/daemon/stop", map[string]any{"confirm_token": "x"}},
		{"/api/multica/daemon/restart", map[string]any{"confirm_token": "x"}},
	}
	for _, tc := range []string{"valid", "corrupt"} {
		tc := tc
		t.Run(tc, func(t *testing.T) {
			for _, call := range calls {
				call := call
				t.Run(call.path, func(t *testing.T) {
					srv, env := startBEnv(t, nil)
					saveTestConnection(t, srv, "https://example.test", "pat-blocked")
					paths := RuntimeContractForHome(env.cfg.Home)
					profilePath, _ := profileConfigPath(env.cfg.Home, "main")
					if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
						t.Fatal(err)
					}
					profileBefore := []byte(`{"token":"pat-blocked","server_url":"https://example.test"}`)
					if err := os.WriteFile(profilePath, profileBefore, 0o600); err != nil {
						t.Fatal(err)
					}
					session, csrf := newBAPISession(t, srv)
					snapshot, _ := srv.runtime.store.Snapshot()
					if tc == "valid" {
						pending := RuntimeModePending{
							Version: RuntimeModePendingVersion, Service: ServiceMultica,
							BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
							Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
							DeleteCredentials: true,
						}
						if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
							t.Fatal(err)
						}
					} else {
						invalid := []byte(`{"version":2,"service":"multica","service":"multica","baseline_revision":1,"target_revision":2,"mode":"takeover","snapshot":{"mode":"takeover"}}`)
						if err := os.WriteFile(paths.Pending, invalid, 0o600); err != nil {
							t.Fatal(err)
						}
					}
					stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
					markerBefore := mustReadFileBytes(t, paths.Marker)
					pendingBefore := mustReadFileBytes(t, paths.Pending)
					credsBefore := countMulticaPATCredentials(snapshot)
					code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, call.path, call.body)
					if code != http.StatusConflict {
						t.Fatalf("%s status=%d body=%v, want 409", call.path, code, payload)
					}
					if msg, _ := payload["error"].(string); !strings.Contains(msg, "模式切换尚未完成") {
						t.Fatalf("%s error=%q, want pending transition reason", call.path, msg)
					}
					if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeTransitionPending) {
						t.Fatalf("recovery err = %v, want ErrRuntimeTransitionPending", srv.runtime.recoveryErr())
					}
					after, _ := srv.runtime.store.Snapshot()
					if after.Revision != snapshot.Revision {
						t.Fatalf("revision changed: %d -> %d", snapshot.Revision, after.Revision)
					}
					if count := countMulticaPATCredentials(after); count != credsBefore {
						t.Fatalf("credentials changed: %d -> %d", credsBefore, count)
					}
					assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
					assertFileBytesEqual(t, paths.Marker, markerBefore)
					assertFileBytesEqual(t, paths.Pending, pendingBefore)
					assertFileBytesEqual(t, profilePath, profileBefore)
					view := srv.runtime.pageView()
					if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery ||
						view.Status.Reason != "模式切换尚未完成" ||
						view.Status.NextStep != "请修复运行标记/状态存储，或恢复备份后重启服务。" {
						t.Fatalf("page recovery status = %+v", view.Status)
					}
				})
			}
		})
	}
	t.Run("concurrent request during normal commit stays healthy", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-initial")
		session, csrf := newBAPISession(t, srv)
		snapshotBefore, _ := srv.runtime.store.Snapshot()
		paths := RuntimeContractForHome(env.cfg.Home)
		entered := make(chan struct{})
		releaseWrite := make(chan struct{})
		var once sync.Once
		var pendingTargetRevision int64
		srv.runtime.store.beforeWriteState = func(*State) error {
			pending, exists, loadErr := LoadRuntimeModePending(paths.Pending)
			if loadErr != nil || !exists {
				return nil
			}
			pendingTargetRevision = pending.TargetRevision
			once.Do(func() { close(entered) })
			<-releaseWrite
			return nil
		}
		saveDone := make(chan error, 1)
		go func() {
			saveDone <- srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-concurrent"})
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			close(releaseWrite)
			select {
			case <-saveDone:
			case <-time.After(2 * time.Second):
			}
			srv.runtime.store.beforeWriteState = nil
			t.Fatal("online pending fixture timed out waiting for entered hook")
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || !exists {
			t.Fatalf("commit did not hold a pending journal while blocked: exists=%v err=%v", exists, loadErr)
		}
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/save", map[string]any{
			"target": target.String(), "pat": "pat-concurrent-request",
		})
		if srv.runtime.recoveryErr() != nil {
			close(releaseWrite)
			<-saveDone
			srv.runtime.store.beforeWriteState = nil
			t.Fatalf("concurrent request while another write held the mutex set recovery: %v", srv.runtime.recoveryErr())
		}
		if code != http.StatusConflict {
			close(releaseWrite)
			<-saveDone
			srv.runtime.store.beforeWriteState = nil
			t.Fatalf("concurrent request status=%d body=%v, want 409 conflict", code, payload)
		}
		if msg, _ := payload["error"].(string); msg != ErrOperationConflict.Error() {
			close(releaseWrite)
			<-saveDone
			srv.runtime.store.beforeWriteState = nil
			t.Fatalf("concurrent request error=%q, want %q", msg, ErrOperationConflict.Error())
		}
		close(releaseWrite)
		if err := <-saveDone; err != nil {
			srv.runtime.store.beforeWriteState = nil
			t.Fatalf("blocked normal commit failed: %v", err)
		}
		srv.runtime.store.beforeWriteState = nil
		if srv.runtime.recoveryErr() != nil {
			t.Fatalf("normal commit ended in recovery: %v", srv.runtime.recoveryErr())
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("normal commit left pending: exists=%v err=%v", exists, loadErr)
		}
		after, _ := srv.runtime.store.Snapshot()
		if pendingTargetRevision <= snapshotBefore.Revision || after.Revision != pendingTargetRevision {
			t.Fatalf("normal commit revision = %d, want pending target %d (before %d)", after.Revision, pendingTargetRevision, snapshotBefore.Revision)
		}
	})
}

func TestSaveConnectionWithPendingOrReadOnlyIsZeroWrite(t *testing.T) {
	srv, env := startBEnv(t, nil)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-old")
	paths := RuntimeContractForHome(env.cfg.Home)
	digest := strings.Repeat("b", 64)
	cleanup := RuntimeProfileCleanup{
		Version: 1, Service: ServiceMultica, Profile: "main",
		TokenDigest: digest, RequestedAt: "2026-12-23T08:30:00Z",
	}
	if err := WriteRuntimeProfileCleanup(paths.Cleanup, cleanup); err != nil {
		t.Fatal(err)
	}
	cleanupBefore, _ := os.ReadFile(paths.Cleanup)
	snapshot, _ := srv.runtime.store.Snapshot()
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	pending := RuntimeModePending{
		Version: RuntimeModePendingVersion, Service: ServiceMultica,
		BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
		Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
		DeleteCredentials: true,
		Cleanup: &RuntimePendingCleanup{
			Profile: "main", TokenDigest: digest, RequestedAt: "2026-12-23T08:30:00Z",
		},
	}
	if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
		t.Fatal(err)
	}
	pendingBefore, _ := os.ReadFile(paths.Pending)
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-sealed-while-pending"}); !errors.Is(err, ErrRuntimeTransitionPending) {
		t.Fatalf("save while pending err=%v, want ErrRuntimeTransitionPending", err)
	}
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	assertFileBytesEqual(t, paths.Cleanup, cleanupBefore)
	assertFileBytesEqual(t, paths.Pending, pendingBefore)
	after, _ := srv.runtime.store.Snapshot()
	if count := countMulticaPATCredentials(after); count != 1 {
		t.Fatalf("pending-blocked save sealed credentials: count=%d", count)
	}
	if err := os.Remove(paths.Pending); err != nil {
		t.Fatal(err)
	}
	srv.runtime.setRecovery(ErrRuntimeStateMismatch)
	if err := srv.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-sealed-readonly"}); !errors.Is(err, ErrRuntimeStateMismatch) {
		t.Fatalf("save while read-only err=%v, want ErrRuntimeStateMismatch", err)
	}
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	assertFileBytesEqual(t, paths.Cleanup, cleanupBefore)
	after, _ = srv.runtime.store.Snapshot()
	if count := countMulticaPATCredentials(after); count != 1 {
		t.Fatalf("read-only save sealed credentials: count=%d", count)
	}
}

func TestRecoverySameModeMarkerNotRewritten(t *testing.T) {
	t.Run("baseline forward-fill with matching marker", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-same")
		profile := NormalizeRuntimeProfile(env.cfg.Profile)
		profilePath, _ := profileConfigPath(env.cfg.Home, profile)
		_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
		profileRaw := []byte(`{"token":"pat-same","server_url":` + `"` + target.String() + `","theme":"dark"}`)
		if err := os.WriteFile(profilePath, profileRaw, 0o640); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := srv.runtime.store.Snapshot()
		paths := RuntimeContractForHome(env.cfg.Home)
		if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, profile, ServiceMultica, ConnectionModeDisabled); err != nil {
			t.Fatal(err)
		}
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode: ConnectionModeDisabled, Snapshot: ServiceConnectionState{Mode: ConnectionModeDisabled},
			DeleteCredentials: true,
			Cleanup: &RuntimePendingCleanup{
				Profile: profile, TokenDigest: profileCleanupDigest("pat-same", target),
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		old := time.Unix(1700000000, 0)
		if err := os.Chtimes(paths.Marker, old, old); err != nil {
			t.Fatal(err)
		}
		markerBefore, _ := os.ReadFile(paths.Marker)
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		if restarted.runtime.recoveryErr() != nil {
			t.Fatalf("recovery: %v", restarted.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		info, err := os.Stat(paths.Marker)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) {
			t.Fatalf("marker rewritten: mtime=%v want=%v", info.ModTime(), old)
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("pending remained exists=%v err=%v", exists, loadErr)
		}
		after, _ := restarted.runtime.store.Snapshot()
		if after.Connections.Multica.Mode != ConnectionModeDisabled {
			t.Fatalf("mode=%q want disabled", after.Connections.Multica.Mode)
		}
		cleaned, _ := os.ReadFile(profilePath)
		if strings.Contains(string(cleaned), "pat-same") || strings.Contains(string(cleaned), "server_url") || !strings.Contains(string(cleaned), "theme") {
			t.Fatalf("profile cleanup = %s", cleaned)
		}
	})
	t.Run("target revision with matching marker", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-committed")
		snapshot, _ := srv.runtime.store.Snapshot()
		saved := snapshot.Connections.Multica.Saved
		paths := RuntimeContractForHome(env.cfg.Home)
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision - 1, TargetRevision: snapshot.Revision,
			Mode: ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode: ConnectionModeTakeover, Saved: copyConnectionRecord(saved),
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		old := time.Unix(1700000000, 0)
		if err := os.Chtimes(paths.Marker, old, old); err != nil {
			t.Fatal(err)
		}
		markerBefore, _ := os.ReadFile(paths.Marker)
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		if restarted.runtime.recoveryErr() != nil {
			t.Fatalf("recovery: %v", restarted.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		info, err := os.Stat(paths.Marker)
		if err != nil {
			t.Fatal(err)
		}
		if !info.ModTime().Equal(old) {
			t.Fatalf("target marker rewritten: mtime=%v want=%v", info.ModTime(), old)
		}
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("pending remained exists=%v err=%v", exists, loadErr)
		}
		if strings.Contains(string(stateBefore), "pat-committed") {
			t.Fatal("fixture unexpectedly stored plaintext PAT")
		}
	})
}

func TestPendingRevisionConflictIsZeroWriteAndManualRecovery(t *testing.T) {
	t.Run("startup recovery", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-conflict")
		snapshot, _ := srv.runtime.store.Snapshot()
		saved := snapshot.Connections.Multica.Saved
		profilePath, _ := profileConfigPath(env.cfg.Home, "main")
		_ = os.MkdirAll(filepath.Dir(profilePath), 0o700)
		profileRaw := []byte(`{"token":"pat-conflict","server_url":"https://example.test"}`)
		if err := os.WriteFile(profilePath, profileRaw, 0o640); err != nil {
			t.Fatal(err)
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision + 10, TargetRevision: snapshot.Revision + 11,
			Mode: ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode: ConnectionModeTakeover, Saved: copyConnectionRecord(saved),
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		pendingBefore, _ := os.ReadFile(paths.Pending)
		old := time.Unix(1700000000, 0)
		_ = os.Chtimes(paths.Marker, old, old)
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeStateMismatch) {
			t.Fatalf("recovery=%v want ErrRuntimeStateMismatch", restarted.runtime.recoveryErr())
		}
		if view := restarted.runtime.pageView(); view.Status.State != MulticaStateRecovery || view.Status.Label != "需人工恢复" {
			t.Fatalf("status=%+v", view.Status)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		assertFileBytesEqual(t, paths.Pending, pendingBefore)
		assertFileBytesEqual(t, profilePath, profileRaw)
		info, _ := os.Stat(paths.Marker)
		if !info.ModTime().Equal(old) {
			t.Fatalf("conflict rewrote marker mtime=%v", info.ModTime())
		}
	})
	t.Run("online forward and commit", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-online")
		snapshot, _ := srv.runtime.store.Snapshot()
		saved := snapshot.Connections.Multica.Saved
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision + 10, TargetRevision: snapshot.Revision + 11,
			Mode: ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode: ConnectionModeTakeover, Saved: copyConnectionRecord(saved),
			},
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		if err := srv.runtime.forwardCommitPendingLocked(pending); !errors.Is(err, ErrRuntimeStateMismatch) {
			t.Fatalf("online forward conflict err=%v, want ErrRuntimeStateMismatch", err)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("online forward wrote pending exists=%v err=%v", exists, loadErr)
		}
		if err := srv.runtime.commitPendingLocked(pending); !errors.Is(err, ErrRuntimeStateMismatch) {
			t.Fatalf("online commit conflict err=%v, want ErrRuntimeStateMismatch", err)
		}
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeStateMismatch) {
			t.Fatalf("online commit recovery=%v", srv.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("online commit wrote pending exists=%v err=%v", exists, loadErr)
		}
		after, _ := srv.runtime.store.Snapshot()
		if after.Revision != snapshot.Revision {
			t.Fatalf("online conflict advanced revision %d -> %d", snapshot.Revision, after.Revision)
		}
	})
}

func TestPendingProfileMismatchIsZeroWriteAndManualRecovery(t *testing.T) {
	t.Run("restart after profile change with pending before marker", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		if err := srv.runtime.store.PutCredential(ServiceMultica, "pat", target, 1, []byte("pat-profile")); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := srv.runtime.store.Snapshot()
		paths := RuntimeContractForHome(env.cfg.Home)
		if _, statErr := os.Stat(paths.Marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("fixture marker exists: %v", statErr)
		}
		profileRaw := []byte(`{"token":"pat-profile","server_url":"https://example.test","theme":"dark"}`)
		workProfile, _ := profileConfigPath(env.cfg.Home, "work")
		_ = os.MkdirAll(filepath.Dir(workProfile), 0o700)
		if err := os.WriteFile(workProfile, profileRaw, 0o640); err != nil {
			t.Fatal(err)
		}
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode: ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{
				Mode: ConnectionModeTakeover,
				Saved: &ConnectionRecord{
					Target: target, Profile: "main",
					CredentialField: "pat", CredentialVersion: 1,
				},
			},
		}
		if err := WriteRuntimeModePending(paths.Pending, pending); err != nil {
			t.Fatal(err)
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		pendingBefore, _ := os.ReadFile(paths.Pending)
		srv.Close()
		env.cfg.Profile = "work"
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer restarted.Close()
		if restarted.runtime.recoveryErr() == nil {
			t.Fatal("profile mismatch did not enter manual recovery")
		}
		if view := restarted.runtime.pageView(); view.Status.State != MulticaStateRecovery || view.Status.Label != "需人工恢复" {
			t.Fatalf("status=%+v", view.Status)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Pending, pendingBefore)
		assertFileBytesEqual(t, workProfile, profileRaw)
		if _, statErr := os.Stat(paths.Marker); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("profile mismatch wrote marker: %v", statErr)
		}
	})
	t.Run("online forward and commit saved profile mismatch", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-online-profile")
		snapshot, _ := srv.runtime.store.Snapshot()
		record := copyConnectionRecord(snapshot.Connections.Multica.Saved)
		record.Profile = "other"
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode:     ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: record},
		}
		paths := RuntimeContractForHome(env.cfg.Home)
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		markerBefore, _ := os.ReadFile(paths.Marker)
		if err := srv.runtime.forwardCommitPendingLocked(pending); !errors.Is(err, ErrRuntimeMarkerCorrupt) {
			t.Fatalf("online forward profile mismatch err=%v, want ErrRuntimeMarkerCorrupt", err)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		if err := srv.runtime.commitPendingLocked(pending); !errors.Is(err, ErrRuntimeMarkerCorrupt) {
			t.Fatalf("online commit profile mismatch err=%v, want ErrRuntimeMarkerCorrupt", err)
		}
		if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeMarkerCorrupt) {
			t.Fatalf("online profile mismatch recovery=%v", srv.runtime.recoveryErr())
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		assertFileBytesEqual(t, paths.Marker, markerBefore)
		if _, exists, loadErr := LoadRuntimeModePending(paths.Pending); loadErr != nil || exists {
			t.Fatalf("profile mismatch wrote pending exists=%v err=%v", exists, loadErr)
		}
	})
	t.Run("online forward and commit effective profile mismatch", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		target, _ := ParseCredentialTarget("https://example.test")
		saveTestConnection(t, srv, target.String(), "pat-effective-profile")
		snapshot, _ := srv.runtime.store.Snapshot()
		saved := copyConnectionRecord(snapshot.Connections.Multica.Saved)
		effective := copyConnectionRecord(saved)
		effective.Profile = "other"
		pending := RuntimeModePending{
			Version: RuntimeModePendingVersion, Service: ServiceMultica,
			BaselineRevision: snapshot.Revision, TargetRevision: snapshot.Revision + 1,
			Mode:     ConnectionModeTakeover,
			Snapshot: ServiceConnectionState{Mode: ConnectionModeTakeover, Saved: saved, Effective: effective},
		}
		stateBefore, _ := os.ReadFile(env.cfg.StateFile)
		if err := srv.runtime.forwardCommitPendingLocked(pending); !errors.Is(err, ErrRuntimeMarkerCorrupt) {
			t.Fatalf("online forward effective mismatch err=%v, want ErrRuntimeMarkerCorrupt", err)
		}
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	})
}

func TestLoginPublishedProfileReadbackVerifiesCanonicalTargetAndCandidateBytes(t *testing.T) {
	target, _ := ParseCredentialTarget("https://example.test")
	candidate := []byte(`{"server_url":"https://example.test","theme":"dark","token":"pat-one"}` + "\n")
	fields, _ := parseJSONObject(candidate)
	valid := ProfileConfig{
		Path: "/synthetic/profile/config.json", Exists: true, Token: "pat-one",
		ServerURL: target.String(), Raw: fields, RawBytes: candidate,
	}
	if err := verifyPublishedLoginProfile(valid, nil, candidate, target, "pat-one"); err != nil {
		t.Fatalf("valid published profile rejected: %v", err)
	}
	wrongBytes := append([]byte(nil), candidate...)
	wrongBytes = append(wrongBytes, ' ')
	if err := verifyPublishedLoginProfile(valid, nil, wrongBytes, target, "pat-one"); err == nil {
		t.Fatal("readback accepted bytes different from candidate")
	}
	otherTarget, _ := ParseCredentialTarget("https://other.test")
	otherCandidate := []byte(`{"server_url":"https://other.test","token":"pat-one"}` + "\n")
	otherFields, _ := parseJSONObject(otherCandidate)
	other := ProfileConfig{
		Exists: true, Token: "pat-one", ServerURL: otherTarget.String(),
		Raw: otherFields, RawBytes: otherCandidate,
	}
	if err := verifyPublishedLoginProfile(other, nil, otherCandidate, target, "pat-one"); err == nil {
		t.Fatal("readback accepted a server_url that does not equal canonical target")
	}
	badToken := valid
	badToken.Token = "pat-other"
	if err := verifyPublishedLoginProfile(badToken, nil, candidate, target, "pat-one"); err == nil {
		t.Fatal("readback accepted wrong token")
	}
	missingURL := []byte(`{"token":"pat-one"}` + "\n")
	missingFields, _ := parseJSONObject(missingURL)
	if err := verifyPublishedLoginProfile(ProfileConfig{Exists: true, Token: "pat-one", Raw: missingFields, RawBytes: missingURL}, nil, missingURL, target, "pat-one"); err == nil {
		t.Fatal("readback accepted profile without server_url")
	}
}

func TestLoginFirstCreationRollsBackAbsentProfileOnStateCommitFailure(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-first")
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	if _, statErr := os.Stat(profilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("profile exists before first creation: %v", statErr)
	}
	store := restarted.runtime.store
	store.beforeWriteState = func(*State) error { return errors.New("synthetic state commit failure") }
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-first", "", "main", nil)
	store.beforeWriteState = nil
	if failure == nil || failure.Class != FailureUnknown || !strings.Contains(failure.Reason, "已恢复原 profile") {
		t.Fatalf("login failure = %+v", failure)
	}
	if _, statErr := os.Stat(profilePath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("first-created profile survived rollback: %v", statErr)
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	if _, exists, loadErr := LoadRuntimeProfileRecovery(paths.Recovery); loadErr != nil || exists {
		t.Fatalf("successful rollback wrote recovery record exists=%v err=%v", exists, loadErr)
	}
	if restarted.runtime.recoveryErr() != nil {
		t.Fatalf("successful rollback entered recovery: %v", restarted.runtime.recoveryErr())
	}
}

func TestLoginRollbackFailureEntersManualRecoveryAndRestartRejectsSavedFallback(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	saveTestConnection(t, restarted, target.String(), "pat-saved")
	profilePath, _ := originalProfile(t, env, target)
	otherProcess := []byte(fmt.Sprintf(`{"token":"pat-saved","server_url":%q,"theme":"other-process"}`, target.String()))
	store := restarted.runtime.store
	store.beforeWriteState = func(*State) error { return errors.New("synthetic state commit failure") }
	restarted.runtime.profilePublishHook = func(phase, path string) {
		if phase == "rollback_before_publish" {
			if writeErr := os.WriteFile(path, otherProcess, 0o640); writeErr != nil {
				t.Errorf("write concurrent profile change: %v", writeErr)
			}
		}
	}
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-saved", "", "main", nil)
	store.beforeWriteState = nil
	restarted.runtime.profilePublishHook = nil
	if failure == nil || failure.Class != FailureWriteVerification || !strings.Contains(failure.Reason, "其他进程修改") {
		t.Fatalf("rollback failure = %+v", failure)
	}
	if !failure.rollbackFailed {
		t.Fatal("rollback failure was not marked as rollback failure")
	}
	assertFileBytesEqual(t, profilePath, otherProcess)
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
	paths := RuntimeContractForHome(env.cfg.Home)
	record, exists, loadErr := LoadRuntimeProfileRecovery(paths.Recovery)
	if loadErr != nil || !exists {
		t.Fatalf("recovery record missing exists=%v err=%v", exists, loadErr)
	}
	if record.Profile != "main" || record.ReasonCode != RuntimeProfileRecoveryProfileModified {
		t.Fatalf("recovery record = %+v", record)
	}
	if _, timeErr := time.Parse(time.RFC3339Nano, record.RecordedAt); timeErr != nil {
		t.Fatalf("recovery record timestamp = %q: %v", record.RecordedAt, timeErr)
	}
	recordRaw, _ := os.ReadFile(paths.Recovery)
	if strings.Contains(string(recordRaw), "pat-saved") || strings.Contains(string(recordRaw), target.String()) || strings.Contains(string(recordRaw), "server_url") {
		t.Fatalf("recovery record leaked profile content: %s", recordRaw)
	}
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	restarted.Close()
	again, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(again.Close)
	if !errors.Is(again.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("restart recovery err = %v, want ErrRuntimeProfileRecovery", again.runtime.recoveryErr())
	}
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	assertFileBytesEqual(t, profilePath, otherProcess)
	view := again.runtime.pageView()
	if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery || !strings.Contains(view.Status.RecoveryAction, "profile.recovery") {
		t.Fatalf("restart recovery view = %+v", view.Status)
	}
	again.runtime.startupAuto()
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	snapshot, _ := again.runtime.store.Snapshot()
	profileCfg, _ := readProfileConfig(env.cfg.Home, "main")
	if again.runtime.effectiveRecord(snapshot, profileCfg) != nil {
		t.Fatal("restart treated Saved as effective while recovery record exists")
	}
	if view.Effective.Active {
		t.Fatalf("page showed effective login during profile recovery: %+v", view.Effective)
	}
}

func TestLoginRunFailureMessageDiffersWhenRollbackFails(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-run")
	profilePath, _ := originalProfile(t, env, target)
	otherProcess := []byte(fmt.Sprintf(`{"token":"pat-run","server_url":%q,"theme":"other-process"}`, target.String()))
	restarted.runtime.store.beforeWriteState = func(*State) error { return errors.New("synthetic state commit failure") }
	restarted.runtime.profilePublishHook = func(phase, path string) {
		if phase == "rollback_before_publish" {
			_ = os.WriteFile(path, otherProcess, 0o640)
		}
	}
	release, err := restarted.runtime.beginWrite()
	if err != nil {
		restarted.runtime.store.beforeWriteState = nil
		t.Fatal(err)
	}
	if _, err := restarted.runtime.ops.StartLoginOwned("session-rollback", false, true, release); err != nil {
		release()
		restarted.runtime.store.beforeWriteState = nil
		t.Fatalf("StartLoginOwned: %v", err)
	}
	waitForTestCondition(t, 3*time.Second, "rollback failure login finish", func() bool {
		op := restarted.runtime.ops.LatestLogin()
		return op != nil && op.Status != "running"
	})
	op := restarted.runtime.ops.LatestLogin()
	restarted.runtime.store.beforeWriteState = nil
	restarted.runtime.profilePublishHook = nil
	if op == nil || op.Status != "failed" {
		t.Fatalf("login operation = %+v", op)
	}
	if strings.Contains(op.Message, "已保留原有 profile 配置") {
		t.Fatalf("rollback failure message still claims profile preserved: %q", op.Message)
	}
	if !strings.Contains(op.Message, "人工恢复") {
		t.Fatalf("rollback failure message missing manual recovery guidance: %q", op.Message)
	}
	assertFileBytesEqual(t, profilePath, otherProcess)
	if _, exists, loadErr := LoadRuntimeProfileRecovery(RuntimeContractForHome(env.cfg.Home).Recovery); loadErr != nil || !exists {
		t.Fatalf("recovery record missing exists=%v err=%v", exists, loadErr)
	}
	waitForTestCondition(t, 2*time.Second, "login operation release write lock", func() bool {
		select {
		case restarted.runtime.opMu <- struct{}{}:
			<-restarted.runtime.opMu
			return true
		default:
			return false
		}
	})
}

func TestProfileMergePublishRejectsConcurrentChangeAndPreservesScene(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-merge")
	profilePath, _ := originalProfile(t, env, target)
	otherProcess := []byte(fmt.Sprintf(`{"token":"pat-merge","server_url":%q,"theme":"other-process","user":"bob"}`, target.String()))
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	beforeSnapshot, _ := restarted.runtime.store.Snapshot()
	restarted.runtime.profilePublishHook = func(phase, path string) {
		if phase == "merge_before_publish" {
			_ = os.WriteFile(path, otherProcess, 0o640)
		}
	}
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-merge", "", "main", nil)
	if failure == nil || failure.Class != FailureWriteVerification || !strings.Contains(failure.Reason, "其他进程修改") {
		t.Fatalf("concurrent merge failure = %+v", failure)
	}
	assertFileBytesEqual(t, profilePath, otherProcess)
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	afterSnapshot, _ := restarted.runtime.store.Snapshot()
	if afterSnapshot.Revision != beforeSnapshot.Revision || afterSnapshot.Connections.Multica.Effective != nil {
		t.Fatalf("concurrent merge wrote state: before=%d after=%+v", beforeSnapshot.Revision, afterSnapshot.Connections.Multica)
	}
	if _, exists, loadErr := LoadRuntimeProfileRecovery(RuntimeContractForHome(env.cfg.Home).Recovery); loadErr != nil || exists {
		t.Fatalf("pre-publish mismatch wrote recovery record exists=%v err=%v", exists, loadErr)
	}
	entries, _ := os.ReadDir(filepath.Dir(profilePath))
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp.") {
			t.Fatalf("pre-publish mismatch left temporary file %s", entry.Name())
		}
	}
}

func TestProfileCleanupPublishRejectsConcurrentChange(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-cleanup-race")
	profile := NormalizeRuntimeProfile(env.cfg.Profile)
	profilePath, _ := profileConfigPath(env.cfg.Home, profile)
	if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
		t.Fatal(err)
	}
	initial := []byte(`{"token":"pat-cleanup-race","server_url":"https://example.test","theme":"dark"}`)
	if err := os.WriteFile(profilePath, initial, 0o600); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	digest := profileCleanupDigest("pat-cleanup-race", snapshot.Connections.Multica.Saved.Target)
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := WriteRuntimeProfileCleanup(paths.Cleanup, RuntimeProfileCleanup{
		Version: 1, Service: ServiceMultica, Profile: profile, TokenDigest: digest,
	}); err != nil {
		t.Fatal(err)
	}
	if err := srv.runtime.store.Update(func(state *State) error {
		state.Connections.Multica = ServiceConnectionState{Mode: ConnectionModeDisabled}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	cleanupBefore, _ := os.ReadFile(paths.Cleanup)
	changed := []byte(`{"token":"pat-cleanup-race","server_url":"https://example.test","theme":"light"}`)
	srv.runtime.profilePublishHook = func(phase, path string) {
		if phase == "cleanup_before_publish" {
			_ = os.WriteFile(path, changed, 0o600)
		}
	}
	err := srv.runtime.retryProfileCleanup()
	if err == nil || !strings.Contains(err.Error(), FailureWriteVerification) || !strings.Contains(err.Error(), "其他进程修改") {
		t.Fatalf("cleanup concurrent change err = %v", err)
	}
	assertFileBytesEqual(t, profilePath, changed)
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	assertFileBytesEqual(t, paths.Cleanup, cleanupBefore)
	if _, exists, loadErr := LoadRuntimeProfileCleanup(paths.Cleanup); loadErr != nil || !exists {
		t.Fatalf("cleanup record disappeared exists=%v err=%v", exists, loadErr)
	}
}

func TestCredentialVersionCounterPersistsAcrossClearRestoreAndLoginHistoryRetained(t *testing.T) {
	srv, _ := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-v1")
	failureSummary := &ResultSummary{
		At: "2026-12-23T08:30:00Z", Status: "失败", Detail: FailureCredentialRejected, CredentialVersion: 1,
	}
	if err := srv.runtime.store.PutLastLogin(failureSummary); err != nil {
		t.Fatal(err)
	}
	if currentLastLoginFailure(srv.runtime.pageView()) == nil {
		t.Fatal("current version failure was not visible before clear")
	}
	if err := srv.runtime.clearCredentials(false); err != nil {
		t.Fatalf("clearCredentials: %v", err)
	}
	snapshot, _ := srv.runtime.store.Snapshot()
	if countMulticaPATCredentials(snapshot) != 0 {
		t.Fatalf("clear kept credentials: %d", countMulticaPATCredentials(snapshot))
	}
	if snapshot.CredentialVersionCounter != 1 || len(snapshot.LoginHistory) != 1 {
		t.Fatalf("after clear counter=%d history=%+v", snapshot.CredentialVersionCounter, snapshot.LoginHistory)
	}
	saveTestConnection(t, srv, "https://example.test", "pat-v2")
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Saved == nil || snapshot.Connections.Multica.Saved.CredentialVersion != 2 {
		t.Fatalf("save after clear version = %+v, want 2", snapshot.Connections.Multica.Saved)
	}
	if snapshot.CredentialVersionCounter != 2 || len(snapshot.LoginHistory) != 1 {
		t.Fatalf("after second save counter=%d history=%+v", snapshot.CredentialVersionCounter, snapshot.LoginHistory)
	}
	view := srv.runtime.pageView()
	if currentLastLoginFailure(view) != nil {
		t.Fatalf("old version failure still matched new saved version: %+v", currentLastLoginFailure(view))
	}
	if notice := overviewNoticeFor(view); notice == nil || notice.Priority != "待登录" {
		t.Fatalf("overview notice after save = %+v, want 待登录", notice)
	}
	if err := srv.runtime.restoreExternal(); err != nil {
		t.Fatalf("restoreExternal: %v", err)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.CredentialVersionCounter != 2 || len(snapshot.LoginHistory) != 1 || countMulticaPATCredentials(snapshot) != 0 {
		t.Fatalf("after restore counter=%d history=%+v creds=%d", snapshot.CredentialVersionCounter, snapshot.LoginHistory, countMulticaPATCredentials(snapshot))
	}
	saveTestConnection(t, srv, "https://example.test", "pat-v3")
	snapshot, _ = srv.runtime.store.Snapshot()
	if snapshot.Connections.Multica.Saved == nil || snapshot.Connections.Multica.Saved.CredentialVersion != 3 {
		t.Fatalf("save after restore version = %+v, want 3", snapshot.Connections.Multica.Saved)
	}
	if snapshot.CredentialVersionCounter != 3 || len(snapshot.LoginHistory) != 1 {
		t.Fatalf("after third save counter=%d history=%+v", snapshot.CredentialVersionCounter, snapshot.LoginHistory)
	}
	if snapshot.LoginHistory[0].Detail != FailureCredentialRejected || snapshot.LoginHistory[0].CredentialVersion != 1 {
		t.Fatalf("login history lost failure entry: %+v", snapshot.LoginHistory)
	}
	view = srv.runtime.pageView()
	if currentLastLoginFailure(view) != nil {
		t.Fatalf("old failure matched after restore/save: %+v", currentLastLoginFailure(view))
	}
	if err := srv.runtime.store.PutLastLogin(&ResultSummary{
		At: "2026-12-23T09:00:00Z", Status: "失败", Detail: FailureTimeout, CredentialVersion: 3,
	}); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = srv.runtime.store.Snapshot()
	if len(snapshot.LoginHistory) != 2 || snapshot.LoginHistory[1].Detail != FailureTimeout {
		t.Fatalf("login history after current failure = %+v", snapshot.LoginHistory)
	}
	view = srv.runtime.pageView()
	if failure := currentLastLoginFailure(view); failure == nil || failure.Detail != FailureTimeout || failure.CredentialVersion != 3 {
		t.Fatalf("current version failure = %+v", failure)
	}
}

func TestCorruptProfileRecoveryRecordEntersManualRecoveryWithoutStateWrite(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-corrupt-record")
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte(`{"version":1,"version":1,"service":"multica","profile":"main","reason_code":"rollback_failed","recorded_at":"2026-12-23T08:30:00Z"}`)
	if err := os.WriteFile(paths.Recovery, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("corrupt recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	view := restarted.runtime.pageView()
	if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery {
		t.Fatalf("corrupt recovery status = %+v", view.Status)
	}
}

func TestLoginProfileRecoveryRecordWriteFailureLeavesProfileUnpublished(t *testing.T) {
	for _, existingProfile := range []bool{false, true} {
		name := "absent_profile"
		if existingProfile {
			name = "existing_profile"
		}
		t.Run(name, func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
			defer stop()
			srv.Close()
			restarted, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(restarted.Close)
			saveTestConnection(t, restarted, target.String(), "pat-recovery-write")
			profilePath, _ := profileConfigPath(env.cfg.Home, "main")
			var original []byte
			if existingProfile {
				profilePath, original = originalProfile(t, env, target)
			}
			stateBefore, _ := os.ReadFile(env.cfg.StateFile)
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			restarted.runtime.profileRecoveryWriteHook = func() {
				if err := os.Mkdir(paths.Recovery, 0o700); err != nil {
					t.Errorf("create recovery directory: %v", err)
				}
			}
			failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-recovery-write", "", "main", nil)
			restarted.runtime.profileRecoveryWriteHook = nil
			if failure == nil || failure.Class != FailureWriteVerification || !failure.manualRecovery || !strings.Contains(failure.Reason, "profile.recovery") {
				t.Fatalf("recovery record write failure = %+v, want manual recovery", failure)
			}
			if existingProfile {
				assertFileBytesEqual(t, profilePath, original)
			} else if _, statErr := os.Stat(profilePath); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("profile was published despite recovery record write failure: %v", statErr)
			}
			assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
			if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
				t.Fatalf("unpublished login recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
			}
		})
	}
}

func TestRuntimeProfileRecoveryCreateOnlyAndOwnedUpdate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, RuntimeProfileRecoveryName)
	base := RuntimeProfileRecovery{
		Version: 1, Service: ServiceMultica, Profile: "main",
		ReasonCode: RuntimeProfileRecoveryProfilePublish, RecordedAt: "2026-12-23T08:30:00Z",
	}
	if err := WriteRuntimeProfileRecovery(path, base); err != nil {
		t.Fatal(err)
	}
	first := mustReadFileBytes(t, path)
	changed := base
	changed.RecordedAt = "2026-12-23T08:31:00Z"
	if err := WriteRuntimeProfileRecovery(path, changed); err == nil {
		t.Fatal("create-only write overwrote an existing recovery record")
	}
	assertFileBytesEqual(t, path, first)

	updated := base
	updated.ReasonCode = RuntimeProfileRecoveryRollbackFailed
	if err := UpdateRuntimeProfileRecovery(path, first, updated); err != nil {
		t.Fatalf("owned update failed: %v", err)
	}
	got, exists, err := LoadRuntimeProfileRecovery(path)
	if err != nil || !exists || got.ReasonCode != RuntimeProfileRecoveryRollbackFailed {
		t.Fatalf("updated record = (%+v, %v, %v)", got, exists, err)
	}
	updatedRaw := mustReadFileBytes(t, path)

	// A record replaced by another object must not be overwritten by a
	// later rollback-reason update.
	external := []byte(`{"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T09:00:00Z"}` + "\n")
	if err := os.WriteFile(path, external, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := UpdateRuntimeProfileRecovery(path, updatedRaw, base); err == nil {
		t.Fatal("owned update overwrote a record replaced by another writer")
	}
	assertFileBytesEqual(t, path, external)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := UpdateRuntimeProfileRecovery(path, updatedRaw, base); err == nil {
		t.Fatal("owned update recreated a removed record")
	}
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("owned update recreated recovery path: %v", statErr)
	}
}

func TestRemoveRuntimeProfileRecoveryOwnedRequiresExactRegularRecord(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, RuntimeProfileRecoveryName)
	expected := []byte(`{"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T08:30:00Z"}` + "\n")
	external := []byte(`{"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T09:00:00Z"}` + "\n")

	if err := os.WriteFile(path, expected, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRuntimeProfileRecoveryOwned(path, expected); err != nil {
		t.Fatalf("owned removal failed: %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owned record still present after removal: %v", err)
	}
	if err := RemoveRuntimeProfileRecoveryOwned(path, expected); !errors.Is(err, errRuntimeProfileRecoveryChanged) {
		t.Fatalf("missing record removal err=%v, want changed", err)
	}

	if err := os.WriteFile(path, external, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRuntimeProfileRecoveryOwned(path, expected); !errors.Is(err, errRuntimeProfileRecoveryChanged) {
		t.Fatalf("replaced record removal err=%v, want changed", err)
	}
	assertFileBytesEqual(t, path, external)

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	linkTarget := filepath.Join(dir, "target")
	targetBytes := []byte("synthetic-target\n")
	if err := os.WriteFile(linkTarget, targetBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(linkTarget, path); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRuntimeProfileRecoveryOwned(path, expected); !errors.Is(err, errRuntimeProfileRecoveryChanged) {
		t.Fatalf("symlink removal err=%v, want changed", err)
	}
	assertFileBytesEqual(t, linkTarget, targetBytes)
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("recovery symlink was removed or replaced: info=%v err=%v", info, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRuntimeProfileRecoveryOwned(path, expected); !errors.Is(err, errRuntimeProfileRecoveryChanged) {
		t.Fatalf("directory removal err=%v, want changed", err)
	}
	if info, err := os.Lstat(path); err != nil || !info.IsDir() {
		t.Fatalf("recovery directory was removed or replaced: info=%v err=%v", info, err)
	}
}

func TestProfileRecoveryUpdateFailureWordingDistinguishesReplacedAndIO(t *testing.T) {
	replaced := profileRecoveryUpdateFailureNote(fmt.Errorf("%w: synthetic", errRuntimeProfileRecoveryChanged))
	if !strings.Contains(replaced, "记录被换过") || strings.Contains(replaced, "读写失败") {
		t.Fatalf("replaced wording = %q, want replaced-record note only", replaced)
	}
	ioFailure := profileRecoveryUpdateFailureNote(errors.New("permission denied"))
	if !strings.Contains(ioFailure, "读写失败") || strings.Contains(ioFailure, "记录被换过") {
		t.Fatalf("io wording = %q, want read/write failure note only", ioFailure)
	}
}

func TestLoginRecoveryCleanupPreservesReplacedValidRecordOnCommitAndRollback(t *testing.T) {
	external := []byte(`{"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T09:00:00Z"}` + "\n")
	for _, tc := range []struct {
		name       string
		failCommit bool
	}{
		{name: "commit_success"},
		{name: "rollback_success", failCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
			defer stop()
			srv.Close()
			restarted, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(restarted.Close)
			pat := "pat-recovery-cleanup-" + tc.name
			saveTestConnection(t, restarted, target.String(), pat)
			profilePath, original := originalProfile(t, env, target)
			stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			restarted.runtime.profilePublishHook = func(phase, _ string) {
				if phase != "merge_after_publish" {
					return
				}
				if writeErr := os.WriteFile(paths.Recovery, external, 0o600); writeErr != nil {
					t.Errorf("replace recovery record: %v", writeErr)
				}
			}
			if tc.failCommit {
				restarted.runtime.store.beforeWriteState = func(*State) error {
					return errors.New("synthetic state commit failure")
				}
			}
			failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, pat, "", "main", nil)
			restarted.runtime.store.beforeWriteState = nil
			restarted.runtime.profilePublishHook = nil
			if failure == nil || !failure.manualRecovery || failure.rollbackFailed {
				t.Fatalf("login failure = %+v, want manual recovery cleanup failure", failure)
			}
			if !strings.Contains(failure.Reason, "profile.recovery") || !strings.Contains(failure.NextStep, "profile.recovery") {
				t.Fatalf("cleanup failure guidance = %+v", failure)
			}
			assertFileBytesEqual(t, paths.Recovery, external)
			if tc.failCommit {
				assertFileBytesEqual(t, profilePath, original)
				assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
				if !strings.Contains(failure.Reason, "已恢复原 profile") {
					t.Fatalf("rollback cleanup failure reason = %q", failure.Reason)
				}
			} else {
				snapshot, snapErr := restarted.runtime.store.Snapshot()
				if snapErr != nil {
					t.Fatal(snapErr)
				}
				if snapshot.LastLogin == nil || snapshot.LastLogin.Status != "成功" {
					t.Fatalf("committed login state = %+v", snapshot.LastLogin)
				}
			}
			if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
				t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
			}
			if release, writeErr := restarted.runtime.beginWrite(); writeErr == nil {
				release()
				t.Fatal("write entry allowed after cleanup failure with replaced record")
			} else if !errors.Is(writeErr, ErrRuntimeProfileRecovery) {
				t.Fatalf("beginWrite err = %v, want ErrRuntimeProfileRecovery", writeErr)
			}
			if saveErr := restarted.runtime.saveConnection(SaveConnectionInput{Target: target.String(), PAT: "pat-after-cleanup-failure"}); !errors.Is(saveErr, ErrRuntimeProfileRecovery) {
				t.Fatalf("saveConnection after cleanup failure = %v, want ErrRuntimeProfileRecovery", saveErr)
			}
			assertFileBytesEqual(t, paths.Recovery, external)
		})
	}
}

func TestLoginRecoveryCleanupMissingRecordUsesConditionalHint(t *testing.T) {
	const hint = "核对 profile；若恢复记录仍在，核对后删除，再重启"
	for _, tc := range []struct {
		name       string
		failCommit bool
	}{
		{name: "commit_success"},
		{name: "rollback_success", failCommit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
			defer stop()
			srv.Close()
			restarted, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(restarted.Close)
			pat := "pat-recovery-missing-" + tc.name
			saveTestConnection(t, restarted, target.String(), pat)
			originalProfile(t, env, target)
			paths := RuntimeContractForHome(env.cfg.Home)
			restarted.runtime.profilePublishHook = func(phase, _ string) {
				if phase != "merge_after_publish" {
					return
				}
				if removeErr := os.Remove(paths.Recovery); removeErr != nil {
					t.Errorf("remove pre-publish recovery record: %v", removeErr)
				}
			}
			if tc.failCommit {
				restarted.runtime.store.beforeWriteState = func(*State) error {
					return errors.New("synthetic state commit failure")
				}
			}
			failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, pat, "", "main", nil)
			restarted.runtime.store.beforeWriteState = nil
			restarted.runtime.profilePublishHook = nil
			if failure == nil || !failure.manualRecovery || failure.rollbackFailed {
				t.Fatalf("login failure = %+v, want manual recovery cleanup failure", failure)
			}
			if !strings.Contains(failure.NextStep, hint) {
				t.Fatalf("missing recovery cleanup next step = %q, want conditional hint %q", failure.NextStep, hint)
			}
			if _, statErr := os.Lstat(paths.Recovery); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("cleanup recreated missing recovery record: %v", statErr)
			}
			if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
				t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
			}
			view := restarted.runtime.pageView()
			if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery || !strings.Contains(view.Status.RecoveryAction, hint) {
				t.Fatalf("page recovery status = %+v, want conditional hint %q", view.Status, hint)
			}
		})
	}
}

func TestLoginRecoveryCreateOnlyPreservesExistingObjectsAndEntersManualRecovery(t *testing.T) {
	validRecord := []byte(`{"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T08:30:00Z"}` + "\n")
	corruptRecord := []byte("synthetic-corrupt-recovery-bytes\n")
	cases := []struct {
		name string
		body []byte
		kind string
	}{
		{name: "valid_record", body: validRecord, kind: "file"},
		{name: "corrupt_file", body: corruptRecord, kind: "file"},
	}
	for _, tc := range cases {
		for _, existingProfile := range []bool{false, true} {
			name := tc.name + "/absent_profile"
			if existingProfile {
				name = tc.name + "/existing_profile"
			}
			t.Run(name, func(t *testing.T) {
				srv, env := startBEnv(t, nil)
				_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
				defer stop()
				srv.Close()
				restarted, err := New(env.cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(restarted.Close)
				saveTestConnection(t, restarted, target.String(), "pat-recovery-create-only")
				profilePath, _ := profileConfigPath(env.cfg.Home, "main")
				var original []byte
				if existingProfile {
					profilePath, original = originalProfile(t, env, target)
				}
				stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
				paths := RuntimeContractForHome(env.cfg.Home)
				if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
					t.Fatal(err)
				}
				restarted.runtime.profileRecoveryWriteHook = func() {
					if writeErr := os.WriteFile(paths.Recovery, tc.body, 0o600); writeErr != nil {
						t.Errorf("inject recovery object: %v", writeErr)
						return
					}
					// Re-assert the injected bytes immediately before the login
					// attempts its create-only recovery write.
					if got := mustReadFileBytes(t, paths.Recovery); !bytes.Equal(got, tc.body) {
						t.Errorf("injected recovery bytes changed: %q", got)
					}
				}
				failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-recovery-create-only", "", "main", nil)
				restarted.runtime.profileRecoveryWriteHook = nil
				if failure == nil || failure.Class != FailureWriteVerification || !failure.manualRecovery ||
					!strings.Contains(failure.Reason, "profile.recovery") || !strings.Contains(failure.NextStep, "profile.recovery") {
					t.Fatalf("login failure = %+v, want manual recovery with profile.recovery guidance", failure)
				}
				wantNextStep := "请先停止 Web 服务并确认 ~/.multica/web-runtime/runtime.lock 已释放，再核对 profile；若恢复记录仍在，核对后删除 ~/.multica/web-runtime/profile.recovery，最后重启服务。"
				if failure.NextStep != wantNextStep {
					t.Fatalf("create-only recovery next step = %q, want %q", failure.NextStep, wantNextStep)
				}
				assertFileBytesEqual(t, paths.Recovery, tc.body)
				if existingProfile {
					assertFileBytesEqual(t, profilePath, original)
				} else if _, statErr := os.Stat(profilePath); !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("profile was published despite existing recovery object: %v", statErr)
				}
				assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
				if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
					t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
				}
				view := restarted.runtime.pageView()
				if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery {
					t.Fatalf("page recovery status = %+v", view.Status)
				}
			})
		}
	}

	t.Run("symlink", func(t *testing.T) {
		srv, env := startBEnv(t, nil)
		_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
		defer stop()
		srv.Close()
		restarted, err := New(env.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(restarted.Close)
		saveTestConnection(t, restarted, target.String(), "pat-recovery-symlink")
		profilePath, original := originalProfile(t, env, target)
		stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
		paths := RuntimeContractForHome(env.cfg.Home)
		if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
			t.Fatal(err)
		}
		targetPath := filepath.Join(t.TempDir(), "recovery-target")
		targetBytes := []byte("synthetic-symlink-target\n")
		if err := os.WriteFile(targetPath, targetBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		restarted.runtime.profileRecoveryWriteHook = func() {
			if linkErr := os.Symlink(targetPath, paths.Recovery); linkErr != nil {
				t.Errorf("inject recovery symlink: %v", linkErr)
			}
		}
		failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-recovery-symlink", "", "main", nil)
		restarted.runtime.profileRecoveryWriteHook = nil
		if failure == nil || failure.Class != FailureWriteVerification || !failure.manualRecovery {
			t.Fatalf("login failure = %+v, want manual recovery", failure)
		}
		info, statErr := os.Lstat(paths.Recovery)
		if statErr != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("recovery symlink was replaced: info=%v err=%v", info, statErr)
		}
		assertFileBytesEqual(t, targetPath, targetBytes)
		assertFileBytesEqual(t, profilePath, original)
		assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
		if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
			t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
		}
	})
}

func TestLoginRollbackReasonUpdateDoesNotOverwriteChangedRecoveryRecord(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-rollback-record-replaced")
	profilePath, _ := originalProfile(t, env, target)
	otherProcess := []byte(fmt.Sprintf(`{"token":"pat-rollback-record-replaced","server_url":%q,"theme":"other-process"}`, target.String()))
	stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	external := []byte(`{"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T09:00:00Z"}` + "\n")
	restarted.runtime.store.beforeWriteState = func(*State) error { return errors.New("synthetic state commit failure") }
	restarted.runtime.profilePublishHook = func(phase, path string) {
		switch phase {
		case "merge_after_publish":
			if writeErr := os.WriteFile(paths.Recovery, external, 0o600); writeErr != nil {
				t.Errorf("replace recovery record: %v", writeErr)
			}
		case "rollback_before_publish":
			if writeErr := os.WriteFile(path, otherProcess, 0o640); writeErr != nil {
				t.Errorf("write concurrent profile change: %v", writeErr)
			}
		}
	}
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-rollback-record-replaced", "", "main", nil)
	restarted.runtime.store.beforeWriteState = nil
	restarted.runtime.profilePublishHook = nil
	if failure == nil || !failure.rollbackFailed || failure.Class != FailureWriteVerification {
		t.Fatalf("rollback failure = %+v, want rollback failure", failure)
	}
	if !strings.Contains(failure.Reason, "记录被换过") {
		t.Fatalf("rollback update failure wording = %q, want replaced-record note", failure.Reason)
	}
	if strings.Contains(failure.Reason, "读写失败") {
		t.Fatalf("replaced record mislabeled as read/write failure: %q", failure.Reason)
	}
	assertFileBytesEqual(t, paths.Recovery, external)
	assertFileBytesEqual(t, profilePath, otherProcess)
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
}

func TestRuntimeGateBlocksMulticaForAnyRecoveryReasonButNotMagpie(t *testing.T) {
	cases := []struct {
		name   string
		reason string
		raw    []byte
	}{
		{name: "profile_publish", reason: RuntimeProfileRecoveryProfilePublish},
		{name: "rollback_failed", reason: RuntimeProfileRecoveryRollbackFailed},
		{name: "profile_modified", reason: RuntimeProfileRecoveryProfileModified},
		{name: "corrupt", raw: []byte(`{"version":1,"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T08:30:00Z"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			paths := RuntimeContractForHome(home)
			if tc.raw != nil {
				if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(paths.Recovery, tc.raw, 0o600); err != nil {
					t.Fatal(err)
				}
			} else if err := WriteRuntimeProfileRecovery(paths.Recovery, RuntimeProfileRecovery{
				Version: 1, Service: ServiceMultica, Profile: "main",
				ReasonCode: tc.reason, RecordedAt: "2026-12-23T08:30:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := WriteTakeoverMarkerForService(paths.Marker, TakeoverMarker{}, false, "main", ServiceMultica, RuntimeModeInherited); err != nil {
				t.Fatal(err)
			}
			renderLog := filepath.Join(home, "render.log")
			render := filepath.Join(home, "render.sh")
			if err := os.WriteFile(render, []byte("#!/bin/sh\necho rendered >> "+renderLog+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			ran := filepath.Join(home, "ran")
			var stdout, stderr bytes.Buffer
			code := RunRuntimeGate(RuntimeGateOptions{
				Home: home, Service: ServiceMultica, Profile: "main",
				RenderCommand: render, Argv: []string{"/bin/sh", "-c", "touch " + ran},
				Stdout: &stdout, Stderr: &stderr,
			})
			if code == 0 {
				t.Fatalf("multica old entry allowed with recovery record; stderr=%s", stderr.String())
			}
			if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("multica old entry command ran despite recovery record")
			}
			if raw, err := os.ReadFile(renderLog); err != nil || strings.TrimSpace(string(raw)) != "rendered" {
				t.Fatalf("Magpie was not rendered before Multica recovery block: %v %q", err, raw)
			}
			if !strings.Contains(stderr.String(), "profile.recovery") {
				t.Fatalf("blocked message does not point to profile.recovery: %s", stderr.String())
			}

			magpieRan := filepath.Join(home, "magpie-ran")
			var magpieOut, magpieErr bytes.Buffer
			magpieCode := RunRuntimeGate(RuntimeGateOptions{
				Home: home, Service: ServiceMagpie, Profile: "main",
				Argv:   []string{"/bin/sh", "-c", "touch " + magpieRan},
				Stdout: &magpieOut, Stderr: &magpieErr,
			})
			if magpieCode != 0 {
				t.Fatalf("Magpie gate blocked by profile recovery record: code=%d stderr=%s", magpieCode, magpieErr.String())
			}
			if _, err := os.Stat(magpieRan); err != nil {
				t.Fatalf("Magpie old entry command did not run: %v", err)
			}

			for _, service := range []string{ServiceMagpie, ServiceMultica} {
				renderOnlyLog := filepath.Join(home, "render-only-"+service+".log")
				renderOnly := filepath.Join(home, "render-only-"+service+".sh")
				if err := os.WriteFile(renderOnly, []byte("#!/bin/sh\necho rendered >> "+renderOnlyLog+"\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				var roOut, roErr bytes.Buffer
				roCode := RunRuntimeGate(RuntimeGateOptions{
					Home: home, Service: service, Profile: "main", RenderOnly: true,
					RenderCommand: renderOnly, Stdout: &roOut, Stderr: &roErr,
				})
				if roCode != 0 {
					t.Fatalf("%s render-only gate blocked by profile recovery record: code=%d stderr=%s", service, roCode, roErr.String())
				}
				if raw, err := os.ReadFile(renderOnlyLog); err != nil || strings.TrimSpace(string(raw)) != "rendered" {
					t.Fatalf("%s render-only did not render despite recovery record: %v %q", service, err, raw)
				}
			}
		})
	}
}

func TestProfilePublishRecoveryRecordBlocksStartupAndWrites(t *testing.T) {
	srv, env := startBEnv(t, nil)
	saveTestConnection(t, srv, "https://example.test", "pat-publish-record")
	paths := RuntimeContractForHome(env.cfg.Home)
	if err := WriteRuntimeProfileRecovery(paths.Recovery, RuntimeProfileRecovery{
		Version: 1, Service: ServiceMultica, Profile: "main",
		ReasonCode: RuntimeProfileRecoveryProfilePublish, RecordedAt: "2026-12-23T08:30:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("profile_publish recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	release, writeErr := restarted.runtime.beginWrite()
	if writeErr == nil {
		release()
		t.Fatal("write entry allowed while profile_publish recovery record exists")
	}
	if !errors.Is(writeErr, ErrRuntimeProfileRecovery) {
		t.Fatalf("beginWrite err = %v, want ErrRuntimeProfileRecovery", writeErr)
	}
	if err := restarted.runtime.saveConnection(SaveConnectionInput{Target: "https://example.test", PAT: "pat-next"}); !errors.Is(err, ErrRuntimeProfileRecovery) {
		t.Fatalf("saveConnection err = %v, want ErrRuntimeProfileRecovery", err)
	}
	restarted.runtime.startupAuto()
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	view := restarted.runtime.pageView()
	if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery {
		t.Fatalf("profile_publish recovery status = %+v", view.Status)
	}
}

func TestOnlineProfileRecoveryRecordBlocksSaveAndLoginWithoutRestart(t *testing.T) {
	validRaw, err := json.Marshal(RuntimeProfileRecovery{
		Version: 1, Service: ServiceMultica, Profile: "main",
		ReasonCode: RuntimeProfileRecoveryProfilePublish, RecordedAt: "2026-12-23T08:30:00Z",
	})
	if err != nil {
		t.Fatal(err)
	}
	validRaw = append(validRaw, '\n')
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "valid", raw: validRaw},
		{name: "corrupt", raw: []byte(`{"version":1,"version":1,"service":"multica","profile":"main","reason_code":"profile_publish","recorded_at":"2026-12-23T08:30:00Z"}`)},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name+"/save", func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			target, _ := ParseCredentialTarget("https://example.test")
			saveTestConnection(t, srv, target.String(), "pat-old")
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.Recovery, tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}
			recordBefore := mustReadFileBytes(t, paths.Recovery)
			stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
			snapshotBefore, _ := srv.runtime.store.Snapshot()
			credsBefore := countMulticaPATCredentials(snapshotBefore)
			session, csrf := newBAPISession(t, srv)
			code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/connection/save", map[string]any{
				"target": target.String(), "pat": "pat-new",
			})
			if code != http.StatusConflict || payload["error"] != "profile 需要人工核对" {
				t.Fatalf("save with online recovery record status=%d body=%v, want 409 manual recovery", code, payload)
			}
			if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
				t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", srv.runtime.recoveryErr())
			}
			snapshotAfter, _ := srv.runtime.store.Snapshot()
			if snapshotAfter.Revision != snapshotBefore.Revision {
				t.Fatalf("revision changed: %d -> %d", snapshotBefore.Revision, snapshotAfter.Revision)
			}
			if count := countMulticaPATCredentials(snapshotAfter); count != credsBefore {
				t.Fatalf("rejected save sealed a PAT: %d -> %d", credsBefore, count)
			}
			assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
			assertFileBytesEqual(t, paths.Recovery, recordBefore)
			view := srv.runtime.pageView()
			if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery || !strings.Contains(view.Status.RecoveryAction, "profile.recovery") {
				t.Fatalf("page recovery status = %+v", view.Status)
			}
		})
		t.Run(tc.name+"/login", func(t *testing.T) {
			marker := filepath.Join(t.TempDir(), "login-invoked")
			srv, env := startBEnv(t, func(env *testEnv) {
				writeFakeMultica(t, env.cfg.MulticaCLI, fmt.Sprintf("if [ \"$3\" = login ]; then touch %q; fi", marker))
			})
			target, _ := ParseCredentialTarget("https://example.test")
			saveTestConnection(t, srv, target.String(), "pat-old")
			profilePath, _ := profileConfigPath(env.cfg.Home, "main")
			if err := os.MkdirAll(filepath.Dir(profilePath), 0o700); err != nil {
				t.Fatal(err)
			}
			profileBefore := []byte(`{"token":"pat-old","server_url":"https://example.test"}`)
			if err := os.WriteFile(profilePath, profileBefore, 0o600); err != nil {
				t.Fatal(err)
			}
			session, csrf := newBAPISession(t, srv)
			code, confirm := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/login/confirm", map[string]any{
				"interrupt_daemon": false, "only_step1": true,
			})
			if code != http.StatusOK {
				t.Fatalf("login confirm status=%d body=%v", code, confirm)
			}
			token, _ := confirm["confirm_token"].(string)
			if token == "" {
				t.Fatal("login confirm missing token")
			}
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := os.MkdirAll(paths.Dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(paths.Recovery, tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}
			recordBefore := mustReadFileBytes(t, paths.Recovery)
			stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
			snapshotBefore, _ := srv.runtime.store.Snapshot()
			code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/login", map[string]any{
				"confirm_token": token, "interrupt_daemon": false, "only_step1": true,
			})
			if code != http.StatusConflict || payload["error"] != "profile 需要人工核对" {
				t.Fatalf("login with online recovery record status=%d body=%v, want 409 manual recovery", code, payload)
			}
			if _, statErr := os.Stat(marker); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("rejected login invoked CLI: %v", statErr)
			}
			if !errors.Is(srv.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
				t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", srv.runtime.recoveryErr())
			}
			snapshotAfter, _ := srv.runtime.store.Snapshot()
			if snapshotAfter.Revision != snapshotBefore.Revision {
				t.Fatalf("revision changed: %d -> %d", snapshotBefore.Revision, snapshotAfter.Revision)
			}
			assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
			assertFileBytesEqual(t, profilePath, profileBefore)
			assertFileBytesEqual(t, paths.Recovery, recordBefore)
			view := srv.runtime.pageView()
			if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery || !strings.Contains(view.Status.RecoveryAction, "profile.recovery") {
				t.Fatalf("page recovery status = %+v", view.Status)
			}
		})
		t.Run(tc.name+"/loginExec", func(t *testing.T) {
			srv, env := startBEnv(t, nil)
			_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
			defer stop()
			srv.Close()
			restarted, err := New(env.cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(restarted.Close)
			saveTestConnection(t, restarted, target.String(), "pat-old")
			profilePath, original := originalProfile(t, env, target)
			paths := RuntimeContractForHome(env.cfg.Home)
			if err := WriteRuntimeProfileRecovery(paths.Recovery, RuntimeProfileRecovery{
				Version: 1, Service: ServiceMultica, Profile: "main",
				ReasonCode: RuntimeProfileRecoveryProfilePublish, RecordedAt: "2026-12-23T08:30:00Z",
			}); err != nil {
				t.Fatal(err)
			}
			if tc.name == "corrupt" {
				if err := os.WriteFile(paths.Recovery, tc.raw, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			recordBefore := mustReadFileBytes(t, paths.Recovery)
			stateBefore := mustReadFileBytes(t, env.cfg.StateFile)
			snapshotBefore, _ := restarted.runtime.store.Snapshot()
			failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-new-online", "", "main", nil)
			if failure == nil || !failure.manualRecovery || failure.Class != FailureWriteVerification {
				t.Fatalf("loginExec failure = %+v, want manual recovery write-verification failure", failure)
			}
			if !strings.Contains(failure.Reason, "profile.recovery") || !strings.Contains(failure.NextStep, "profile.recovery") {
				t.Fatalf("loginExec failure lacks recovery reason/next step: %+v", failure)
			}
			wantNextStep := "请先停止 Web 服务并确认 ~/.multica/web-runtime/runtime.lock 已释放，再核对 profile；若恢复记录仍在，核对后删除 ~/.multica/web-runtime/profile.recovery，最后重启服务。"
			if failure.NextStep != wantNextStep {
				t.Fatalf("loginExec existing-record next step = %q, want %q", failure.NextStep, wantNextStep)
			}
			if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
				t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
			}
			assertFileBytesEqual(t, profilePath, original)
			assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
			assertFileBytesEqual(t, paths.Recovery, recordBefore)
			snapshotAfter, _ := restarted.runtime.store.Snapshot()
			if snapshotAfter.Revision != snapshotBefore.Revision {
				t.Fatalf("revision changed: %d -> %d", snapshotBefore.Revision, snapshotAfter.Revision)
			}
			view := restarted.runtime.pageView()
			if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery || !strings.Contains(view.Status.RecoveryAction, "profile.recovery") {
				t.Fatalf("page recovery status = %+v", view.Status)
			}
		})
	}
}

func TestLoginOperationPreservesManualRecoveryOverRevisionConflict(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-commit-remove")
	originalProfile(t, env, target)
	paths := RuntimeContractForHome(env.cfg.Home)
	restarted.runtime.profilePublishHook = func(phase, _ string) {
		if phase != "merge_after_publish" {
			return
		}
		record, exists, loadErr := LoadRuntimeProfileRecovery(paths.Recovery)
		if loadErr != nil || !exists || record.ReasonCode != RuntimeProfileRecoveryProfilePublish {
			t.Errorf("pre-publish recovery record = (%+v, %v, %v)", record, exists, loadErr)
		}
		if removeErr := os.Remove(paths.Recovery); removeErr != nil {
			t.Errorf("remove pre-publish recovery record: %v", removeErr)
		}
		if mkdirErr := os.Mkdir(paths.Recovery, 0o700); mkdirErr != nil {
			t.Errorf("replace recovery record with directory: %v", mkdirErr)
		}
	}
	session, csrf := newBAPISession(t, restarted)
	snapshotBefore, _ := restarted.runtime.store.Snapshot()
	historyBefore := len(snapshotBefore.LoginHistory)
	code, confirm := apiJSONCall(t, restarted, session, csrf, http.MethodPost, "/api/multica/login/confirm", map[string]any{
		"interrupt_daemon": false, "only_step1": false,
	})
	if code != http.StatusOK {
		t.Fatalf("login confirm status=%d body=%v", code, confirm)
	}
	token, _ := confirm["confirm_token"].(string)
	if token == "" {
		t.Fatal("login confirm missing token")
	}
	code, started := apiJSONCall(t, restarted, session, csrf, http.MethodPost, "/api/multica/login", map[string]any{
		"confirm_token": token, "interrupt_daemon": false, "only_step1": false,
	})
	if code != http.StatusAccepted {
		t.Fatalf("login start status=%d body=%v", code, started)
	}
	opID, _ := started["operation_id"].(string)
	if opID == "" {
		t.Fatalf("login start missing operation_id: %v", started)
	}
	var op map[string]any
	deadline := time.Now().Add(3 * time.Second)
	for {
		code, op = apiJSONCall(t, restarted, session, csrf, http.MethodGet, "/api/multica/operations/"+opID, nil)
		if code != http.StatusOK {
			t.Fatalf("operation get status=%d body=%v", code, op)
		}
		if status, _ := op["status"].(string); status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("login operation did not finish: %v", op)
		}
		time.Sleep(10 * time.Millisecond)
	}
	restarted.runtime.profilePublishHook = nil
	if op["status"] != "failed" {
		t.Fatalf("operation status = %v, want failed (not conflict)", op["status"])
	}
	steps, _ := op["steps"].([]any)
	if len(steps) != 3 {
		t.Fatalf("operation steps = %v", op["steps"])
	}
	step1, _ := steps[0].(map[string]any)
	step2, _ := steps[1].(map[string]any)
	step3, _ := steps[2].(map[string]any)
	if step1["status"] != "failed" || step2["status"] != "skipped" || step3["status"] != "skipped" {
		t.Fatalf("operation step statuses = %v", op["steps"])
	}
	failure, _ := step1["failure"].(map[string]any)
	if failure == nil || !strings.Contains(fmt.Sprint(failure["reason"]), "profile.recovery") || !strings.Contains(fmt.Sprint(failure["next_step"]), "profile.recovery") {
		t.Fatalf("step 1 failure = %v, want manual recovery reason and next step", failure)
	}
	snapshotAfter, _ := restarted.runtime.store.Snapshot()
	if snapshotAfter.Revision != snapshotBefore.Revision+1 {
		t.Fatalf("revision = %d, want exactly one increase from %d", snapshotAfter.Revision, snapshotBefore.Revision)
	}
	if len(snapshotAfter.LoginHistory) != historyBefore+1 {
		t.Fatalf("login history length = %d, want %d (only the committed success)", len(snapshotAfter.LoginHistory), historyBefore+1)
	}
	if snapshotAfter.LastLogin == nil || snapshotAfter.LastLogin.Status != "成功" {
		t.Fatalf("last login = %+v, want committed success preserved", snapshotAfter.LastLogin)
	}
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
}

func TestLoginRecoveryRecordRemovalFailureEntersManualRecoveryAndStopsStartupAuto(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	callsLog := filepath.Join(env.dir, "all-calls.log")
	scriptPath := env.cfg.MulticaCLI
	scriptRaw, err := os.ReadFile(scriptPath)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimPrefix(string(scriptRaw), "#!/bin/sh\n")
	wrapped := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> \"$FAKE_CALL_LOG\"\n" + body
	if err := os.WriteFile(scriptPath, []byte(wrapped), 0o755); err != nil {
		t.Fatal(err)
	}
	baseEnviron := env.cfg.Environ
	env.cfg.Environ = func() []string {
		return append(append([]string(nil), baseEnviron()...), "FAKE_CALL_LOG="+callsLog)
	}
	env.cfg.Env = func(key string) string {
		if key == "MULTICA_TOKEN" {
			return "inherited-secret"
		}
		return ""
	}
	env.cfg.ServerURL = target.String()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	profilePath, _ := profileConfigPath(env.cfg.Home, "main")
	paths := RuntimeContractForHome(env.cfg.Home)
	restarted.runtime.profilePublishHook = func(phase, _ string) {
		if phase != "merge_after_publish" {
			return
		}
		record, exists, loadErr := LoadRuntimeProfileRecovery(paths.Recovery)
		if loadErr != nil || !exists || record.ReasonCode != RuntimeProfileRecoveryProfilePublish {
			t.Errorf("pre-publish recovery record = (%+v, %v, %v)", record, exists, loadErr)
		}
		if removeErr := os.Remove(paths.Recovery); removeErr != nil {
			t.Errorf("remove pre-publish recovery record: %v", removeErr)
		}
		if mkdirErr := os.Mkdir(paths.Recovery, 0o700); mkdirErr != nil {
			t.Errorf("replace recovery record with directory: %v", mkdirErr)
		}
	}
	restarted.runtime.startupAuto()
	restarted.runtime.profilePublishHook = nil
	if !strings.Contains(string(mustReadFileBytes(t, callsLog)), "login") {
		t.Fatal("startup auto did not perform inherited login")
	}
	calls := string(mustReadFileBytes(t, callsLog))
	if strings.Contains(calls, "workspace") || strings.Contains(calls, "daemon") {
		t.Fatalf("startup auto continued after recovery record removal failure: %s", calls)
	}
	profileCfg, profileErr := readProfileConfig(env.cfg.Home, NormalizeRuntimeProfile(env.cfg.Profile))
	if profileErr != nil || !profileCfg.HasLogin() || !tokenMatches(profileCfg.Token, "inherited-secret") {
		t.Fatalf("login profile not published before removal failure: cfg=%+v err=%v", profileCfg, profileErr)
	}
	if _, statErr := os.Stat(profilePath); statErr != nil {
		t.Fatalf("profile missing after published login: %v", statErr)
	}
	snapshot, _ := restarted.runtime.store.Snapshot()
	if snapshot.LastLogin == nil || snapshot.LastLogin.Status != "成功" {
		t.Fatalf("state commit not preserved after removal failure: %+v", snapshot.LastLogin)
	}
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("removal failure recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
	view := restarted.runtime.pageView()
	if view.Status.State != MulticaStateRecovery || !view.Status.ManualRecovery || !strings.Contains(view.Status.RecoveryAction, "profile.recovery") {
		t.Fatalf("removal failure status = %+v", view.Status)
	}
	if _, statErr := os.Stat(callsLog); statErr != nil {
		t.Fatal(statErr)
	}
}

func TestLoginRollbackSuccessRecoveryRecordRemovalFailureEntersManualRecovery(t *testing.T) {
	srv, env := startBEnv(t, nil)
	_, target, stop := fakeMulticaWrapper(t, env, "tunnel")
	defer stop()
	srv.Close()
	restarted, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restarted.Close)
	saveTestConnection(t, restarted, target.String(), "pat-rollback-remove")
	profilePath, original := originalProfile(t, env, target)
	stateBefore, _ := os.ReadFile(env.cfg.StateFile)
	paths := RuntimeContractForHome(env.cfg.Home)
	restarted.runtime.profilePublishHook = func(phase, _ string) {
		if phase != "merge_after_publish" {
			return
		}
		record, exists, loadErr := LoadRuntimeProfileRecovery(paths.Recovery)
		if loadErr != nil || !exists || record.ReasonCode != RuntimeProfileRecoveryProfilePublish {
			t.Errorf("pre-publish recovery record = (%+v, %v, %v)", record, exists, loadErr)
		}
		if removeErr := os.Remove(paths.Recovery); removeErr != nil {
			t.Errorf("remove pre-publish recovery record: %v", removeErr)
		}
		if mkdirErr := os.Mkdir(paths.Recovery, 0o700); mkdirErr != nil {
			t.Errorf("replace recovery record with directory: %v", mkdirErr)
		}
	}
	restarted.runtime.store.beforeWriteState = func(*State) error { return errors.New("synthetic state commit failure") }
	failure := restarted.runtime.loginExec(ConnectionModeTakeover, target, "pat-rollback-remove", "", "main", nil)
	restarted.runtime.store.beforeWriteState = nil
	restarted.runtime.profilePublishHook = nil
	if failure == nil || !failure.manualRecovery || failure.rollbackFailed {
		t.Fatalf("rollback recovery removal failure = %+v", failure)
	}
	if !strings.Contains(failure.Reason, "已恢复原 profile") || !strings.Contains(failure.Reason, "profile.recovery") {
		t.Fatalf("rollback recovery removal failure reason = %q", failure.Reason)
	}
	assertFileBytesEqual(t, profilePath, original)
	assertFileBytesEqual(t, env.cfg.StateFile, stateBefore)
	if !errors.Is(restarted.runtime.recoveryErr(), ErrRuntimeProfileRecovery) {
		t.Fatalf("rollback removal failure recovery err = %v, want ErrRuntimeProfileRecovery", restarted.runtime.recoveryErr())
	}
}

func TestCleanupProcessGroupNeverSignalsUnprovenOrReusedGroup(t *testing.T) {
	signals := 0
	closed := 0
	ops := processGroupOps{
		probe: func(int) bool { return true },
		owned: func(int, string) bool { return false },
		signal: func(int, syscall.Signal) error {
			signals++
			return nil
		},
		listMembers: func(int) ([]int, error) { return []int{4242}, nil },
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			return processGroupMemberIdentity{pid: pid, handle: 51}, nil
		},
		memberOwned: func(processGroupMemberIdentity, string) bool { return false },
		signalIdentity: func(processGroupMemberIdentity, syscall.Signal) error {
			signals++
			return nil
		},
		closeIdentity: func(processGroupMemberIdentity) { closed++ },
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4242, marker: "identity"}, time.Now().Add(time.Second), ops)
	if !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("unproven group cleanup err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if signals != 0 {
		t.Fatalf("unproven reused group received %d signals, want 0", signals)
	}
	if closed != 1 {
		t.Fatalf("unproven member identity close count = %d, want 1", closed)
	}
	unprovenLifecycle := newProcessGroupLifecycle(ops.withDefaults(), processGroupMemberIdentity{pid: 4242, handle: 50}, true, nil, true)
	if signalOwnedProcessGroup(processGroupIdentity{pid: 4242, marker: "identity"}, syscall.SIGTERM, ops, unprovenLifecycle) {
		t.Fatal("signalOwnedProcessGroup claimed an unproven group was signalled")
	}
	if signals != 0 {
		t.Fatalf("unproven reused group received %d signals after stop attempt, want 0", signals)
	}

	missingSignals := 0
	missingOps := processGroupOps{
		probe: func(int) bool { return false },
		owned: func(int, string) bool { return true },
		signal: func(int, syscall.Signal) error {
			missingSignals++
			return nil
		},
	}
	if err := cleanupProcessGroup(processGroupIdentity{pid: 4242, marker: "identity"}, time.Time{}, missingOps); err != nil {
		t.Fatalf("missing group cleanup err=%v, want nil", err)
	}
	if missingSignals != 0 {
		t.Fatalf("missing group received %d signals, want 0", missingSignals)
	}

	ownedSignals := []syscall.Signal{}
	ownedOps := processGroupOps{
		probe:         func(int) bool { return false },
		owned:         func(int, string) bool { return true },
		closeIdentity: func(processGroupMemberIdentity) {},
		signal: func(_ int, sig syscall.Signal) error {
			ownedSignals = append(ownedSignals, sig)
			return syscall.ESRCH
		},
	}
	ownedLifecycle := newProcessGroupLifecycle(ownedOps.withDefaults(), processGroupMemberIdentity{pid: 4242, handle: 51}, true, nil, true)
	if !signalOwnedProcessGroup(processGroupIdentity{pid: 4242, marker: "identity"}, syscall.SIGTERM, ownedOps, ownedLifecycle) {
		t.Fatal("proven owned group signal was not sent")
	}
	if len(ownedSignals) != 1 || ownedSignals[0] != syscall.SIGTERM {
		t.Fatalf("owned group signals=%v, want SIGTERM", ownedSignals)
	}
}

func TestCleanupProcessGroupAfterReapMissingMemberIdentitySendsNoSignals(t *testing.T) {
	groupSignals := 0
	memberSignals := 0
	closed := 0
	ops := processGroupOps{
		probe: func(int) bool { return true },
		signal: func(int, syscall.Signal) error {
			groupSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) { return []int{4101, 4102}, nil },
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			if pid == 4101 {
				return processGroupMemberIdentity{pid: pid, handle: 71}, nil
			}
			return processGroupMemberIdentity{}, errors.New("synthetic pidfd unavailable")
		},
		memberOwned: func(processGroupMemberIdentity, string) bool { return true },
		signalIdentity: func(processGroupMemberIdentity, syscall.Signal) error {
			memberSignals++
			return nil
		},
		closeIdentity: func(processGroupMemberIdentity) { closed++ },
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4100, marker: "identity"}, time.Now().Add(time.Second), ops)
	if !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("missing member identity cleanup err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if !strings.Contains(err.Error(), "synthetic pidfd unavailable") {
		t.Fatalf("missing member identity cleanup dropped underlying error: %v", err)
	}
	if groupSignals != 0 || memberSignals != 0 {
		t.Fatalf("missing identity sent signals: group=%d member=%d, want 0/0", groupSignals, memberSignals)
	}
	if closed != 1 {
		t.Fatalf("acquired identity close count = %d, want 1", closed)
	}

	platformSignals := 0
	platformOps := processGroupOps{
		probe: func(int) bool { return true },
		signal: func(int, syscall.Signal) error {
			platformSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) {
			return nil, errors.New("synthetic platform cannot obtain identity")
		},
	}
	err = cleanupProcessGroup(processGroupIdentity{pid: 4100, marker: "identity"}, time.Now().Add(time.Second), platformOps)
	if !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("platform without identity cleanup err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if platformSignals != 0 {
		t.Fatalf("platform without identity received %d group signals, want 0", platformSignals)
	}
}

func TestCleanupProcessGroupAfterReapMemberVanishesBeforeSignalNeverSignalsGroup(t *testing.T) {
	groupSignals := 0
	var memberSignals []processGroupMemberIdentity
	closed := 0
	probes := 0
	ops := processGroupOps{
		probe: func(int) bool {
			probes++
			return true
		},
		signal: func(int, syscall.Signal) error {
			groupSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) { return []int{4201}, nil },
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			return processGroupMemberIdentity{pid: pid, handle: 91}, nil
		},
		memberOwned: func(identity processGroupMemberIdentity, marker string) bool {
			return identity.pid == 4201 && identity.handle == 91 && marker == "identity"
		},
		signalIdentity: func(identity processGroupMemberIdentity, sig syscall.Signal) error {
			memberSignals = append(memberSignals, identity)
			if sig != syscall.SIGKILL {
				t.Errorf("member signal = %v, want SIGKILL", sig)
			}
			return syscall.ESRCH
		},
		closeIdentity: func(processGroupMemberIdentity) { closed++ },
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4200, marker: "identity"}, time.Now().Add(80*time.Millisecond), ops)
	if !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("vanished member cleanup err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if probes < 4 {
		t.Fatalf("vanished member cleanup returned after %d probes, want retries until deadline", probes)
	}
	if groupSignals != 0 {
		t.Fatalf("vanished member sent %d numeric group signals, want 0", groupSignals)
	}
	if len(memberSignals) == 0 {
		t.Fatal("vanished member was never signalled through its proven identity")
	}
	for _, identity := range memberSignals {
		if identity.pid != 4201 || identity.handle != 91 {
			t.Fatalf("member identity signals = %+v, want only the proven identity", memberSignals)
		}
	}
	if closed != len(memberSignals) {
		t.Fatalf("vanished member identity close count = %d, want %d", closed, len(memberSignals))
	}
}

func TestCleanupProcessGroupAfterReapEmptyMembersWaitsForProbeDisappearance(t *testing.T) {
	groupSignals := 0
	memberSignals := 0
	probes := 0
	lists := 0
	ops := processGroupOps{
		probe: func(int) bool {
			probes++
			return probes < 4
		},
		signal: func(int, syscall.Signal) error {
			groupSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) {
			lists++
			return nil, nil
		},
		openIdentity: func(int) (processGroupMemberIdentity, error) {
			return processGroupMemberIdentity{}, errors.New("empty member list must not open identities")
		},
		memberOwned: func(processGroupMemberIdentity, string) bool { return false },
		signalIdentity: func(processGroupMemberIdentity, syscall.Signal) error {
			memberSignals++
			return nil
		},
		closeIdentity: func(processGroupMemberIdentity) {},
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4300, marker: "identity"}, time.Now().Add(time.Second), ops)
	if err != nil {
		t.Fatalf("empty member list cleanup err=%v, want nil after probe disappeared", err)
	}
	if groupSignals != 0 || memberSignals != 0 {
		t.Fatalf("empty member list sent signals: group=%d member=%d, want 0/0", groupSignals, memberSignals)
	}
	if probes < 4 || lists < 2 {
		t.Fatalf("empty member list cleanup probes=%d lists=%d, want retries before probe disappeared", probes, lists)
	}
}

func TestCleanupProcessGroupAfterReapVanishedMemberAtOpenProcessesRemainingMember(t *testing.T) {
	groupSignals := 0
	var memberSignals []processGroupMemberIdentity
	closed := 0
	probeGone := false
	ops := processGroupOps{
		probe: func(int) bool { return !probeGone },
		signal: func(int, syscall.Signal) error {
			groupSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) { return []int{4401, 4402}, nil },
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			if pid == 4401 {
				return processGroupMemberIdentity{}, syscall.ESRCH
			}
			if pid != 4402 {
				return processGroupMemberIdentity{}, errors.New("unexpected member pid")
			}
			return processGroupMemberIdentity{pid: pid, handle: 102}, nil
		},
		memberOwned: func(identity processGroupMemberIdentity, marker string) bool {
			return identity.pid == 4402 && identity.handle == 102 && marker == "identity"
		},
		signalIdentity: func(identity processGroupMemberIdentity, sig syscall.Signal) error {
			memberSignals = append(memberSignals, identity)
			if sig != syscall.SIGKILL {
				t.Errorf("member signal = %v, want SIGKILL", sig)
			}
			probeGone = true
			return nil
		},
		closeIdentity: func(processGroupMemberIdentity) { closed++ },
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4400, marker: "identity"}, time.Now().Add(time.Second), ops)
	if err != nil {
		t.Fatalf("vanished member at open cleanup err=%v, want nil", err)
	}
	if groupSignals != 0 {
		t.Fatalf("vanished member at open sent %d numeric group signals, want 0", groupSignals)
	}
	if len(memberSignals) != 1 || memberSignals[0].pid != 4402 || memberSignals[0].handle != 102 {
		t.Fatalf("member identity signals = %+v, want remaining proven member only", memberSignals)
	}
	if closed != 1 {
		t.Fatalf("acquired identity close count = %d, want 1", closed)
	}
}

func TestCleanupProcessGroupAfterReapSignalESRCHContinuesUntilProbeDisappears(t *testing.T) {
	groupSignals := 0
	var memberSignals []processGroupMemberIdentity
	closed := 0
	probes := 0
	lists := 0
	ops := processGroupOps{
		probe: func(int) bool {
			probes++
			return probes < 4
		},
		signal: func(int, syscall.Signal) error {
			groupSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) {
			lists++
			return []int{4501}, nil
		},
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			return processGroupMemberIdentity{pid: pid, handle: 103}, nil
		},
		memberOwned: func(identity processGroupMemberIdentity, marker string) bool {
			return identity.pid == 4501 && identity.handle == 103 && marker == "identity"
		},
		signalIdentity: func(identity processGroupMemberIdentity, sig syscall.Signal) error {
			memberSignals = append(memberSignals, identity)
			if sig != syscall.SIGKILL {
				t.Errorf("member signal = %v, want SIGKILL", sig)
			}
			return syscall.ESRCH
		},
		closeIdentity: func(processGroupMemberIdentity) { closed++ },
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4500, marker: "identity"}, time.Now().Add(time.Second), ops)
	if err != nil {
		t.Fatalf("signal ESRCH cleanup err=%v, want nil after probe disappeared", err)
	}
	if groupSignals != 0 {
		t.Fatalf("signal ESRCH sent %d numeric group signals, want 0", groupSignals)
	}
	if probes < 4 || lists < 2 {
		t.Fatalf("signal ESRCH cleanup probes=%d lists=%d, want retry before probe disappeared", probes, lists)
	}
	if len(memberSignals) < 2 {
		t.Fatalf("signal ESRCH tried %d identities, want retries before probe disappeared", len(memberSignals))
	}
	for _, identity := range memberSignals {
		if identity.pid != 4501 || identity.handle != 103 {
			t.Fatalf("member identity signals = %+v, want only proven identity", memberSignals)
		}
	}
	if closed != len(memberSignals) {
		t.Fatalf("signal ESRCH identity close count = %d, want %d", closed, len(memberSignals))
	}
}

func TestCleanupProcessGroupAfterReapVanishedUnprovenMemberWaitsForProbeDisappearance(t *testing.T) {
	groupSignals := 0
	memberSignals := 0
	closed := 0
	probes := 0
	lists := 0
	ops := processGroupOps{
		probe: func(int) bool {
			probes++
			return probes < 4
		},
		signal: func(int, syscall.Signal) error {
			groupSignals++
			return nil
		},
		listMembers: func(int) ([]int, error) {
			lists++
			if lists == 1 {
				return []int{4601}, nil
			}
			return nil, nil
		},
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			return processGroupMemberIdentity{pid: pid, handle: 112}, nil
		},
		memberOwned: func(processGroupMemberIdentity, string) bool { return false },
		signalIdentity: func(processGroupMemberIdentity, syscall.Signal) error {
			memberSignals++
			return nil
		},
		closeIdentity: func(processGroupMemberIdentity) { closed++ },
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: 4600, marker: "identity"}, time.Now().Add(time.Second), ops)
	if err != nil {
		t.Fatalf("vanished unproven member cleanup err=%v, want nil after probe disappeared", err)
	}
	if groupSignals != 0 || memberSignals != 0 {
		t.Fatalf("vanished unproven member sent signals: group=%d member=%d, want 0/0", groupSignals, memberSignals)
	}
	if closed != 1 {
		t.Fatalf("vanished unproven identity close count = %d, want 1", closed)
	}
	if probes < 4 || lists < 3 {
		t.Fatalf("vanished unproven member cleanup probes=%d lists=%d, want retry with empty live list", probes, lists)
	}
}

func TestStaleConfirmTokenRejectsRetainedDaemonGenerationChange(t *testing.T) {
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := `if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  trap 'exit 0' TERM
  exec sleep 30
fi
exit 0
`
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	env.cfg.MulticaCLI = script
	env.cfg.RunCommand = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("multica 0.17.1\n"), nil
	}
	env.cfg.ResolveHostIP = func(string) ([]string, error) { return []string{"93.184.216.34"}, nil }
	env.cfg.Env = func(string) string { return "" }
	env.cfg.Environ = func() []string { return []string{"PATH=/usr/bin:/bin"} }
	env.cfg.DaemonStartGrace = 50 * time.Millisecond
	env.cfg.DaemonStopGrace = 500 * time.Millisecond
	srv, err := New(env.cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	target, _ := ParseCredentialTarget("https://example.test")
	saveTestConnection(t, srv, target.String(), "pat-retained-confirm")

	var mu sync.Mutex
	cleanupCalls := 0
	failingCleanup := func(int, time.Time) error {
		mu.Lock()
		cleanupCalls++
		mu.Unlock()
		return errors.New("synthetic injected cleanup failure")
	}
	callCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return cleanupCalls
	}

	// Generation 1 is retained after failed cleanup.
	srv.runtime.daemon.cleanupGroupOverride = failingCleanup
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start first daemon: %v", err)
	}
	if err := srv.runtime.stopDaemonOwned(); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("first retained stop err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	session, csrf := newBAPISession(t, srv)
	code, prepare := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop/prepare", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("retained stop prepare status=%d body=%v", code, prepare)
	}
	staleToken, _ := prepare["confirm_token"].(string)
	if staleToken == "" {
		t.Fatalf("retained stop prepare missing token: %v", prepare)
	}

	// Clear generation 1 and retain a different generation while the token is
	// still alive.
	srv.runtime.daemon.cleanupGroupOverride = nil
	if err := srv.runtime.stopDaemonOwned(); err != nil {
		t.Fatalf("clear retained generation 1: %v", err)
	}
	srv.runtime.daemon.cleanupGroupOverride = failingCleanup
	if err := srv.runtime.daemon.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start second daemon: %v", err)
	}
	if err := srv.runtime.stopDaemonOwned(); !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("second retained stop err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	callsBefore := callCount()
	code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop", map[string]any{"confirm_token": staleToken})
	if code != http.StatusConflict {
		t.Fatalf("stale retained generation stop status=%d body=%v, want 409", code, payload)
	}
	if payload["error"] != "连接或 daemon 状态已变化，请重新确认。" {
		t.Fatalf("stale retained generation stop error=%v", payload["error"])
	}
	if callsAfter := callCount(); callsAfter != callsBefore {
		t.Fatalf("stale token executed retained cleanup recheck: calls %d -> %d", callsBefore, callsAfter)
	}
	srv.runtime.daemon.cleanupGroupOverride = nil
	if err := srv.runtime.stopDaemonOwned(); err != nil {
		t.Fatalf("clear retained generation 2: %v", err)
	}
}

func seedInheritedProfileLogin(t *testing.T, env *testEnv) {
	t.Helper()
	path, err := profileConfigPath(env.cfg.Home, NormalizeRuntimeProfile(env.cfg.Profile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`{"token":"pat-inherited-test","server_url":"https://example.test"}`)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func decodeMulticaPageView(t *testing.T, payload map[string]any) MulticaPageView {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var view MulticaPageView
	if err := json.Unmarshal(raw, &view); err != nil {
		t.Fatal(err)
	}
	return view
}

func TestDaemonManualStopStateAndOverviewCard(t *testing.T) {
	script := filepath.Join(t.TempDir(), "fake-multica")
	body := "#!/bin/sh\nif [ \"$3\" = \"daemon\" ] && [ \"$4\" = \"start\" ]; then exec sleep 30; fi\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	srv, _ := startBEnv(t, func(env *testEnv) {
		env.cfg.MulticaCLI = script
		env.cfg.DaemonStartGrace = 50 * time.Millisecond
		env.cfg.DaemonStopGrace = 500 * time.Millisecond
		seedInheritedProfileLogin(t, env)
	})
	session, csrf := newBAPISession(t, srv)

	code, startPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/start", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("daemon start code=%d payload=%v", code, startPayload)
	}
	startView := decodeMulticaPageView(t, startPayload)
	if startView.Status.State != MulticaStateRunning || startView.Status.Label != "运行中" {
		t.Fatalf("started view = %+v", startView.Status)
	}
	if srv.runtime.daemon.IntentionalStop() {
		t.Fatal("started daemon retained intentional stop marker")
	}
	code, prepare := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop/prepare", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("daemon stop prepare code=%d payload=%v", code, prepare)
	}
	token, _ := prepare["confirm_token"].(string)
	code, stopPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/stop", map[string]any{"confirm_token": token})
	if code != http.StatusOK {
		t.Fatalf("daemon stop code=%d payload=%v", code, stopPayload)
	}
	stopView := decodeMulticaPageView(t, stopPayload)
	if stopView.Status.State == MulticaStateDaemonError || stopView.Status.State != MulticaStateStopped {
		t.Fatalf("manual stop state = %q, want stopped (view=%+v)", stopView.Status.State, stopView.Status)
	}
	if stopView.Status.Label != "已停止" || stopView.Status.Reason != "daemon 已由管理员手动停止。" || stopView.Status.NextStep != "需要时重新启动 daemon。" {
		t.Fatalf("manual stop copy = %+v", stopView.Status)
	}
	if stopView.Daemon.Running || stopView.Daemon.Failure != nil || stopView.Status.DaemonRunning {
		t.Fatalf("manual stop daemon/failure = %+v", stopView)
	}
	if stopView.Daemon.Detail != "daemon 已由管理员手动停止。" {
		t.Fatalf("manual stop daemon detail = %q", stopView.Daemon.Detail)
	}
	if !srv.runtime.daemon.IntentionalStop() {
		t.Fatal("manual stop did not record intentional stop marker")
	}
	if notice := overviewNoticeFor(stopView); notice != nil {
		t.Fatalf("stopped overview top notice = %+v, want nil", notice)
	}

	overviewPayload := apiJSONCallGet(t, srv, session, "/api/overview")
	rawOverview, err := json.Marshal(overviewPayload)
	if err != nil {
		t.Fatal(err)
	}
	var overview Overview
	if err := json.Unmarshal(rawOverview, &overview); err != nil {
		t.Fatal(err)
	}
	if overview.Multica == nil || overview.Multica.State != MulticaStateStopped || overview.Multica.Label != "已停止" || overview.Multica.DaemonRunning || overview.Multica.Notice != nil {
		t.Fatalf("stopped overview api = %+v", overview.Multica)
	}
	if overview.Multica.DaemonDetail != "daemon 已由管理员手动停止。" {
		t.Fatalf("stopped overview daemon detail = %q", overview.Multica.DaemonDetail)
	}
	multicaHTML := performRequest(srv, http.MethodGet, "/multica", nil, nil, session).Body.String()
	if !strings.Contains(multicaHTML, "daemon 已由管理员手动停止。") {
		t.Fatalf("stopped Multica page missing manual-stop detail")
	}
	html := performRequest(srv, http.MethodGet, "/", nil, nil, session)
	if html.Code != http.StatusOK {
		t.Fatalf("overview status = %d", html.Code)
	}
	bodyHTML := html.Body.String()
	for _, want := range []string{`<strong>已停止</strong>`, `<a class="button-link" href="/multica">启动 daemon</a>`, "daemon 已由管理员手动停止。"} {
		if !strings.Contains(bodyHTML, want) {
			t.Errorf("stopped overview HTML missing %q", want)
		}
	}
	if strings.Contains(bodyHTML, `class="notice row priority"`) || strings.Contains(bodyHTML, "未启动") {
		t.Errorf("stopped overview HTML kept notice banner or wrong daemon card")
	}

	// Starting through the page API clears the intentional stop marker.
	code, restartPayload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/start", map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("daemon restart code=%d payload=%v", code, restartPayload)
	}
	if srv.runtime.daemon.IntentionalStop() {
		t.Fatal("restart did not clear intentional stop marker")
	}
	restartView := decodeMulticaPageView(t, restartPayload)
	if restartView.Status.State != MulticaStateRunning {
		t.Fatalf("restarted state = %q, want running", restartView.Status.State)
	}
}

func TestDaemonStartupFailureAndAbnormalExitStayDaemonError(t *testing.T) {
	t.Run("startup failure", func(t *testing.T) {
		script := filepath.Join(t.TempDir(), "fake-multica")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		srv, _ := startBEnv(t, func(env *testEnv) {
			env.cfg.MulticaCLI = script
			env.cfg.DaemonStartGrace = time.Second
			seedInheritedProfileLogin(t, env)
		})
		session, csrf := newBAPISession(t, srv)
		if code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/start", map[string]any{}); code == http.StatusOK {
			t.Fatalf("failing daemon start unexpectedly succeeded: %v", payload)
		}
		view := srv.runtime.pageView()
		if view.Status.State != MulticaStateDaemonError || view.Status.Label != "daemon 异常" {
			t.Fatalf("startup failure state = %+v", view.Status)
		}
		if view.Status.State == MulticaStateStopped || view.Daemon.Failure == nil {
			t.Fatalf("startup failure missing daemon failure: %+v", view)
		}
		if notice := overviewNoticeFor(view); notice == nil || notice.Priority != "登录或 daemon 异常" {
			t.Fatalf("startup failure notice = %+v", notice)
		}
		html := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
		if !strings.Contains(html, `<strong>daemon 异常</strong>`) || strings.Contains(html, `href="/multica">启动 daemon</a>`) {
			t.Errorf("startup failure overview card did not show daemon 异常")
		}
	})

	t.Run("abnormal exit after start grace", func(t *testing.T) {
		script := filepath.Join(t.TempDir(), "fake-multica")
		body := "#!/bin/sh\nif [ \"$3\" = \"daemon\" ] && [ \"$4\" = \"start\" ]; then sleep 0.2; exit 1; fi\nexit 0\n"
		if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		srv, _ := startBEnv(t, func(env *testEnv) {
			env.cfg.MulticaCLI = script
			env.cfg.DaemonStartGrace = 20 * time.Millisecond
			seedInheritedProfileLogin(t, env)
		})
		session, csrf := newBAPISession(t, srv)
		code, payload := apiJSONCall(t, srv, session, csrf, http.MethodPost, "/api/multica/daemon/start", map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("daemon start code=%d payload=%v", code, payload)
		}
		waitForTestCondition(t, 3*time.Second, "daemon abnormal exit recorded", func() bool {
			view := srv.runtime.pageView()
			return !view.Daemon.Running && view.Status.State == MulticaStateDaemonError
		})
		view := srv.runtime.pageView()
		if view.Status.Label != "daemon 异常" || view.Status.State == MulticaStateStopped || view.Daemon.Failure == nil {
			t.Fatalf("abnormal exit view = %+v", view)
		}
		if srv.runtime.daemon.IntentionalStop() {
			t.Fatal("abnormal exit was marked as intentional stop")
		}
		html := performRequest(srv, http.MethodGet, "/", nil, nil, session).Body.String()
		if !strings.Contains(html, `<strong>daemon 异常</strong>`) || strings.Contains(html, "未启动") {
			t.Errorf("abnormal exit overview card did not show daemon 异常")
		}
	})
}
