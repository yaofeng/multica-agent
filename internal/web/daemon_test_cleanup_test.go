package web

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

// registerDaemonBusyLoopCleanup adds bounded cleanup for a daemon fixture that
// intentionally spins forever. Cleanup is independent of the daemon stop path:
// the test holds the child's os.Process identity (a pidfd on Linux) from its
// startup and signals only that exact main process through it. Once Wait has
// reaped the child, Go refuses the signal, so a reused PID/PGID is never
// touched. The busy-loop shell is its own process-group leader, so killing the
// main process ends the fixture; waiting for the group to disappear is bounded.
func registerDaemonBusyLoopCleanup(t *testing.T, runner *DaemonRunner, pid int) {
	t.Helper()
	var proc *os.Process
	ownIdentity := false
	if candidate, err := os.FindProcess(pid); err == nil &&
		candidate.WithHandle(func(uintptr) {}) == nil {
		// Open and keep a test-owned pidfd identity right after discovery.
		proc = candidate
		ownIdentity = true
	} else {
		runner.mu.Lock()
		if runner.cmd != nil {
			proc = runner.cmd.Process
		}
		runner.mu.Unlock()
	}
	if proc == nil || proc.Pid != pid {
		t.Fatalf("daemon runner has no process handle for busy-loop pid %d", pid)
	}
	t.Cleanup(func() {
		if err := proc.Signal(syscall.SIGKILL); err != nil &&
			!errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
			t.Logf("busy-loop daemon %d identity cleanup: %v", pid, err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
				if ownIdentity {
					_ = proc.Release()
				}
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		if ownIdentity {
			_ = proc.Release()
		}
		t.Logf("busy-loop daemon process group %d still present after bounded cleanup", pid)
	})
}
