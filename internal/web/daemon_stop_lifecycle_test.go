package web

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func startDaemonStopOrderingRunner(t *testing.T, ops processGroupOps) *DaemonRunner {
	t.Helper()
	env := newTestEnv(t)
	script := filepath.Join(env.dir, "fake-multica")
	body := "#!/bin/sh\nif [ \"$3\" = \"daemon\" ] && [ \"$4\" = \"start\" ]; then exec sleep 30; fi\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := env.cfg.withDefaults()
	cfg.MulticaCLI = script
	cfg.DaemonStartGrace = 50 * time.Millisecond
	runner := NewDaemonRunner(cfg)
	runner.groupOps = ops
	runner.cleanupGroupOverride = func(int, time.Time) error { return nil }
	target, _ := ParseCredentialTarget("https://example.test")
	if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
		t.Fatalf("start daemon: %v", err)
	}
	t.Cleanup(func() { _ = runner.Stop(time.Second) })
	return runner
}

func daemonStopHandles(t *testing.T, runner *DaemonRunner) (int, chan struct{}) {
	t.Helper()
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.cmd == nil || runner.cmd.Process == nil || runner.exited == nil {
		t.Fatal("daemon runner has no active child handles")
	}
	return runner.cmd.Process.Pid, runner.exited
}

func daemonGroupLifecycle(t *testing.T, runner *DaemonRunner) *processGroupLifecycle {
	t.Helper()
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if runner.groupLifecycle == nil {
		t.Fatal("daemon runner has no active process-group lifecycle")
	}
	return runner.groupLifecycle
}

func advanceDaemonReap(t *testing.T, runner *DaemonRunner, releaseWait ...func()) {
	t.Helper()
	pid, exited := daemonStopHandles(t, runner)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("kill daemon main process %d: %v", pid, err)
	}
	for _, release := range releaseWait {
		release()
	}
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		t.Fatal("daemon main process reap was not recorded")
	}
}

func TestStopUntilNumericGroupSignalRequiresUnreapedMainIdentity(t *testing.T) {
	t.Run("reap advances during ownership proof", func(t *testing.T) {
		var proofCalls atomic.Int32
		proofEntered := make(chan struct{})
		releaseProof := make(chan struct{})
		exitWait := make(chan struct{})
		var exitWaitOnce sync.Once
		releaseExitWait := func() { exitWaitOnce.Do(func() { close(exitWait) }) }
		t.Cleanup(releaseExitWait)
		var mu sync.Mutex
		var signals []syscall.Signal
		var openCalls int
		ops := processGroupOps{
			openIdentity: func(pid int) (processGroupMemberIdentity, error) {
				mu.Lock()
				openCalls++
				mu.Unlock()
				return processGroupMemberIdentity{pid: pid, handle: 17, native: true}, nil
			},
			closeIdentity: func(processGroupMemberIdentity) {},
			waitIdentityExit: func(processGroupMemberIdentity) (bool, error) {
				<-exitWait
				return true, nil
			},
			owned: func(int, string) bool {
				proofCalls.Add(1)
				close(proofEntered)
				<-releaseProof
				return true
			},
			signal: func(_ int, sig syscall.Signal) error {
				mu.Lock()
				signals = append(signals, sig)
				mu.Unlock()
				return nil
			},
		}
		runner := startDaemonStopOrderingRunner(t, ops)
		result := make(chan error, 1)
		go func() { result <- runner.StopUntil(time.Now().Add(2 * time.Second)) }()
		select {
		case <-proofEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("StopUntil did not start ownership proof")
		}
		advanceDaemonReap(t, runner, releaseExitWait)
		close(releaseProof)
		if err := <-result; err != nil {
			t.Fatalf("StopUntil after reap during proof err=%v, want nil", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(signals) != 0 {
			t.Fatalf("StopUntil sent numeric group signals after reap during proof: %v", signals)
		}
		if proofCalls.Load() != 1 {
			t.Fatalf("ownership proof calls = %d, want 1", proofCalls.Load())
		}
		if openCalls != 1 {
			t.Fatalf("main fixed identity opens = %d, want 1", openCalls)
		}
	})

	t.Run("reap advances after proof before send", func(t *testing.T) {
		var proofCalls atomic.Int32
		proofPassed := make(chan struct{})
		releaseSend := make(chan struct{})
		exitWait := make(chan struct{})
		var exitWaitOnce sync.Once
		releaseExitWait := func() { exitWaitOnce.Do(func() { close(exitWait) }) }
		t.Cleanup(releaseExitWait)
		var mu sync.Mutex
		var signals []syscall.Signal
		ops := processGroupOps{
			openIdentity: func(pid int) (processGroupMemberIdentity, error) {
				return processGroupMemberIdentity{pid: pid, handle: 18, native: true}, nil
			},
			closeIdentity: func(processGroupMemberIdentity) {},
			waitIdentityExit: func(processGroupMemberIdentity) (bool, error) {
				<-exitWait
				return true, nil
			},
			owned: func(int, string) bool {
				proofCalls.Add(1)
				return true
			},
			afterProof: func() {
				close(proofPassed)
				<-releaseSend
			},
			signal: func(_ int, sig syscall.Signal) error {
				mu.Lock()
				signals = append(signals, sig)
				mu.Unlock()
				return nil
			},
		}
		runner := startDaemonStopOrderingRunner(t, ops)
		result := make(chan error, 1)
		go func() { result <- runner.StopUntil(time.Now().Add(2 * time.Second)) }()
		select {
		case <-proofPassed:
		case <-time.After(2 * time.Second):
			t.Fatal("StopUntil did not complete ownership proof")
		}
		advanceDaemonReap(t, runner, releaseExitWait)
		close(releaseSend)
		if err := <-result; err != nil {
			t.Fatalf("StopUntil after reap before send err=%v, want nil", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(signals) != 0 {
			t.Fatalf("StopUntil sent numeric group signals after proof race: %v", signals)
		}
		if proofCalls.Load() != 1 {
			t.Fatalf("ownership proof calls = %d, want 1", proofCalls.Load())
		}
	})

	t.Run("fixed identity unavailable signals only main process", func(t *testing.T) {
		env := newTestEnv(t)
		pidPath := filepath.Join(env.dir, "daemon.pid")
		readyPath := filepath.Join(env.dir, "ready")
		termPath := filepath.Join(env.dir, "term.log")
		script := filepath.Join(env.dir, "fake-multica")
		body := fmt.Sprintf(`START_PPID="$(ps -o ppid= -p $$ | tr -d ' ')"
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  echo $$ > %q
  trap 'echo term >> %q; trap "" TERM' TERM
  touch %q
  while :; do
    [ "$(ps -o ppid= -p $$ | tr -d ' ')" = "$START_PPID" ] || exit 1
    sleep 0.05
  done
fi
exit 0
`, pidPath, termPath, readyPath)
		if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
		var mu sync.Mutex
		ownedCalls := 0
		var signals []syscall.Signal
		openErr := errors.New("synthetic fixed identity unavailable")
		ops := processGroupOps{
			openIdentity:  func(int) (processGroupMemberIdentity, error) { return processGroupMemberIdentity{}, openErr },
			closeIdentity: func(processGroupMemberIdentity) {},
			owned: func(int, string) bool {
				mu.Lock()
				ownedCalls++
				mu.Unlock()
				return true
			},
			signal: func(_ int, sig syscall.Signal) error {
				mu.Lock()
				signals = append(signals, sig)
				mu.Unlock()
				return nil
			},
		}
		cfg := env.cfg.withDefaults()
		cfg.MulticaCLI = script
		cfg.DaemonStartGrace = 50 * time.Millisecond
		cfg.DaemonStopGrace = 800 * time.Millisecond
		runner := NewDaemonRunner(cfg)
		runner.groupOps = ops
		runner.cleanupGroupOverride = func(int, time.Time) error { return nil }
		target, _ := ParseCredentialTarget("https://example.test")
		if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
			t.Fatalf("start daemon: %v", err)
		}
		pid := registerDaemonBusyLoopCleanup(t, runner)
		waitForTestCondition(t, 2*time.Second, "daemon pid", func() bool {
			_, err := os.Stat(pidPath)
			return err == nil
		})
		pidRaw, _ := os.ReadFile(pidPath)
		recordedPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
		if err != nil || recordedPID <= 0 {
			t.Fatalf("daemon pid=%q err=%v", pidRaw, err)
		}
		if recordedPID != pid {
			t.Fatalf("daemon pid file=%d does not match started process=%d", recordedPID, pid)
		}
		waitForTestCondition(t, 2*time.Second, "daemon ready", func() bool {
			_, err := os.Stat(readyPath)
			return err == nil
		})
		if err := runner.StopUntil(time.Now().Add(800 * time.Millisecond)); err != nil {
			t.Fatalf("StopUntil unavailable identity err=%v, want nil", err)
		}
		raw, err := os.ReadFile(termPath)
		if err != nil || !strings.Contains(string(raw), "term") {
			t.Fatalf("main process did not receive TERM: raw=%q err=%v", raw, err)
		}
		waitForTestCondition(t, 2*time.Second, "main process killed", func() bool {
			return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
		})
		mu.Lock()
		defer mu.Unlock()
		if ownedCalls != 0 {
			t.Fatalf("ownership proof ran %d times without fixed identity, want 0", ownedCalls)
		}
		if len(signals) != 0 {
			t.Fatalf("numeric group signals sent without fixed identity: %v", signals)
		}
	})
}

func TestStopUntilWaitFailureDisablesNumericGroupSignals(t *testing.T) {
	cases := []struct {
		name    string
		waitErr error
	}{
		{name: "wait unavailable"},
		{name: "wait error", waitErr: errors.New("synthetic exit wait error")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			pidPath := filepath.Join(env.dir, "daemon.pid")
			readyPath := filepath.Join(env.dir, "ready")
			termPath := filepath.Join(env.dir, "term.log")
			script := filepath.Join(env.dir, "fake-multica")
			body := fmt.Sprintf(`START_PPID="$(ps -o ppid= -p $$ | tr -d ' ')"
if [ "$3" = "daemon" ] && [ "$4" = "start" ]; then
  echo $$ > %q
  trap 'echo term >> %q; trap "" TERM' TERM
  touch %q
  while :; do
    [ "$(ps -o ppid= -p $$ | tr -d ' ')" = "$START_PPID" ] || exit 1
    sleep 0.05
  done
fi
exit 0
`, pidPath, termPath, readyPath)
			if err := os.WriteFile(script, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
				t.Fatal(err)
			}
			var mu sync.Mutex
			waitCalls := 0
			ownedCalls := 0
			var groupSignals []syscall.Signal
			var events []string
			record := func(event string) {
				mu.Lock()
				events = append(events, event)
				mu.Unlock()
			}
			ops := processGroupOps{
				openIdentity: func(pid int) (processGroupMemberIdentity, error) {
					return processGroupMemberIdentity{pid: pid, handle: 33, native: true}, nil
				},
				closeIdentity: func(processGroupMemberIdentity) { record("close") },
				waitIdentityExit: func(processGroupMemberIdentity) (bool, error) {
					mu.Lock()
					waitCalls++
					mu.Unlock()
					return false, tc.waitErr
				},
				owned: func(int, string) bool {
					mu.Lock()
					ownedCalls++
					mu.Unlock()
					return true
				},
				signal: func(_ int, sig syscall.Signal) error {
					mu.Lock()
					groupSignals = append(groupSignals, sig)
					mu.Unlock()
					return nil
				},
			}
			cfg := env.cfg.withDefaults()
			cfg.MulticaCLI = script
			cfg.DaemonStartGrace = 50 * time.Millisecond
			cfg.DaemonStopGrace = 800 * time.Millisecond
			runner := NewDaemonRunner(cfg)
			runner.groupOps = ops
			runner.cleanupGroupOverride = func(int, time.Time) error {
				record("cleanup")
				return nil
			}
			target, _ := ParseCredentialTarget("https://example.test")
			if err := runner.Start(ConnectionModeTakeover, target, "fp"); err != nil {
				t.Fatalf("start daemon: %v", err)
			}
			pid := registerDaemonBusyLoopCleanup(t, runner)
			waitForTestCondition(t, 2*time.Second, "daemon pid", func() bool {
				pidRaw, err := os.ReadFile(pidPath)
				if err != nil {
					return false
				}
				pid, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
				return err == nil && pid > 0
			})
			pidRaw, _ := os.ReadFile(pidPath)
			recordedPID, err := strconv.Atoi(strings.TrimSpace(string(pidRaw)))
			if err != nil || recordedPID <= 0 {
				t.Fatalf("daemon pid=%q err=%v", pidRaw, err)
			}
			if recordedPID != pid {
				t.Fatalf("daemon pid file=%d does not match started process=%d", recordedPID, pid)
			}
			waitForTestCondition(t, 2*time.Second, "daemon ready", func() bool {
				_, err := os.Stat(readyPath)
				return err == nil
			})
			lifecycle := daemonGroupLifecycle(t, runner)
			waitForTestCondition(t, 2*time.Second, "numeric group signals disabled before Wait", func() bool {
				return lifecycle.numericGroupSignalsDisabled()
			})
			if err := runner.StopUntil(time.Now().Add(800 * time.Millisecond)); err != nil {
				t.Fatalf("StopUntil with unobservable exit wait err=%v, want nil", err)
			}
			raw, err := os.ReadFile(termPath)
			if err != nil || !strings.Contains(string(raw), "term") {
				t.Fatalf("main process did not receive TERM: raw=%q err=%v", raw, err)
			}
			waitForTestCondition(t, 2*time.Second, "main process killed", func() bool {
				return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
			})
			mu.Lock()
			calls, owned, sent := waitCalls, ownedCalls, append([]syscall.Signal(nil), groupSignals...)
			gotEvents := append([]string(nil), events...)
			mu.Unlock()
			if calls != 1 {
				t.Fatalf("exit wait calls = %d, want 1", calls)
			}
			if owned != 0 {
				t.Fatalf("ownership proof ran %d times after group signals were disabled, want 0", owned)
			}
			if len(sent) != 0 {
				t.Fatalf("numeric group signals sent with unobservable exit wait: %v", sent)
			}
			if len(gotEvents) < 2 || gotEvents[0] != "cleanup" || gotEvents[1] != "close" {
				t.Fatalf("fixed identity release order = %v, want cleanup before close", gotEvents)
			}
		})
	}
}

func TestStopUntilDegradationDuringProofRejectsNumericGroupSignal(t *testing.T) {
	var waitCalls atomic.Int32
	waitEntered := make(chan struct{})
	waitRelease := make(chan struct{})
	proofEntered := make(chan struct{})
	proofRelease := make(chan struct{})
	var waitOnce, proofOnce, waitEnteredOnce, proofEnteredOnce sync.Once
	releaseWait := func() { waitOnce.Do(func() { close(waitRelease) }) }
	releaseProof := func() { proofOnce.Do(func() { close(proofRelease) }) }
	t.Cleanup(func() {
		releaseWait()
		releaseProof()
	})
	var mu sync.Mutex
	var groupSignals []syscall.Signal
	ops := processGroupOps{
		openIdentity: func(pid int) (processGroupMemberIdentity, error) {
			return processGroupMemberIdentity{pid: pid, handle: 19, native: true}, nil
		},
		closeIdentity: func(processGroupMemberIdentity) {},
		waitIdentityExit: func(processGroupMemberIdentity) (bool, error) {
			waitCalls.Add(1)
			waitEnteredOnce.Do(func() { close(waitEntered) })
			<-waitRelease
			return false, errors.New("synthetic exit wait error during proof")
		},
		owned: func(int, string) bool {
			proofEnteredOnce.Do(func() { close(proofEntered) })
			<-proofRelease
			return true
		},
		signal: func(_ int, sig syscall.Signal) error {
			mu.Lock()
			groupSignals = append(groupSignals, sig)
			mu.Unlock()
			return nil
		},
	}
	runner := startDaemonStopOrderingRunner(t, ops)
	pid, _ := daemonStopHandles(t, runner)
	lifecycle := daemonGroupLifecycle(t, runner)
	result := make(chan error, 1)
	go func() { result <- runner.StopUntil(time.Now().Add(2 * time.Second)) }()
	select {
	case <-proofEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("StopUntil did not enter ownership proof")
	}
	select {
	case <-waitEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("exit wait did not start")
	}
	releaseWait()
	waitForTestCondition(t, 2*time.Second, "numeric group signals disabled during proof", func() bool {
		return lifecycle.numericGroupSignalsDisabled()
	})
	releaseProof()
	if err := <-result; err != nil {
		t.Fatalf("StopUntil after degradation during proof err=%v, want nil", err)
	}
	waitForTestCondition(t, 2*time.Second, "main process exited after fallback handshake", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
	mu.Lock()
	sent := append([]syscall.Signal(nil), groupSignals...)
	mu.Unlock()
	if len(sent) != 0 {
		t.Fatalf("numeric group signals sent after degradation during proof: %v", sent)
	}
	if waitCalls.Load() != 1 {
		t.Fatalf("exit wait calls = %d, want 1", waitCalls.Load())
	}
}
