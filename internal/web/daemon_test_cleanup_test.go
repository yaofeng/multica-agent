package web

import (
	"errors"
	"os"
	"syscall"
	"testing"
	"time"
)

func waitForTestProcessGroupGone(pid int) bool {
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(-pid, 0), syscall.ESRCH) {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

// registerDaemonBusyLoopCleanup adds bounded cleanup for a daemon fixture that
// intentionally spins forever. Cleanup is independent of the daemon stop path:
// the test holds the child's os.Process identity (a pidfd on Linux) from its
// startup and signals only that exact main process through it. Before using
// the test-owned identity, it verifies that process still holds this
// generation's ownership marker; otherwise it falls back to the runner's Go
// process handle. Once Wait has reaped the child, Go refuses the signal, so a
// reused PID/PGID is never touched. The busy-loop shell is its own
// process-group leader, so killing the main process ends the fixture; waiting
// for the group to disappear is bounded.
func registerDaemonBusyLoopCleanup(t *testing.T, runner *DaemonRunner, pid int) {
	t.Helper()
	runner.mu.Lock()
	marker := runner.groupMarker
	var fallbackProc *os.Process
	if runner.cmd != nil {
		fallbackProc = runner.cmd.Process
	}
	runner.mu.Unlock()

	var proc *os.Process
	ownIdentity := false
	if marker != "" {
		if candidate, err := os.FindProcess(pid); err == nil {
			owned := false
			if candidate.Pid == pid && candidate.WithHandle(func(handle uintptr) {
				owned = processGroupMemberHoldsMarker(
					processGroupMemberIdentity{pid: pid, handle: int(handle)},
					marker,
				)
			}) == nil && owned {
				proc = candidate
				ownIdentity = true
			} else {
				_ = candidate.Release()
			}
		}
	}
	if proc == nil {
		proc = fallbackProc
	}

	fallbackCleanup := func() {
		if marker == "" {
			t.Logf("busy-loop daemon %d has no handle or ownership marker for fallback cleanup", pid)
		} else if err := cleanupProcessGroup(
			processGroupIdentity{pid: pid, marker: marker},
			time.Now().Add(2*time.Second),
			defaultProcessGroupOps(),
		); err != nil {
			t.Logf("busy-loop daemon %d fallback cleanup: %v", pid, err)
		}
		if !waitForTestProcessGroupGone(pid) {
			t.Logf("busy-loop daemon process group %d still present after bounded cleanup", pid)
		}
	}
	if proc == nil || proc.Pid != pid {
		if ownIdentity && proc != nil {
			_ = proc.Release()
		}
		// Register fallback cleanup before failing so a fixture process is not
		// left behind solely because no safe handle was available.
		t.Cleanup(fallbackCleanup)
		t.Fatalf("daemon runner has no process handle for busy-loop pid %d", pid)
	}
	t.Cleanup(func() {
		if err := proc.Signal(syscall.SIGKILL); err != nil &&
			!errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH) {
			t.Logf("busy-loop daemon %d identity cleanup: %v", pid, err)
		}
		if !waitForTestProcessGroupGone(pid) {
			t.Logf("busy-loop daemon process group %d still present after bounded cleanup", pid)
		}
		if ownIdentity {
			_ = proc.Release()
		}
	})
}
