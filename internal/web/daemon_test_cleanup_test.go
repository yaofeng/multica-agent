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

// registerDaemonBusyLoopCleanup registers bounded cleanup immediately after a
// daemon fixture starts and returns its real numeric pid. Cleanup is
// independent of the daemon stop path and runner.groupOps stubs: it directly
// SIGKILLs both the captured main pid and its process group, ignoring ESRCH
// when the fixture has already exited. The ownership marker is still checked
// when available, and a missing runner handle is reported only after cleanup
// has been registered so a failing assertion cannot orphan the fixture.
func registerDaemonBusyLoopCleanup(t *testing.T, runner *DaemonRunner) int {
	t.Helper()
	runner.mu.Lock()
	marker := runner.groupMarker
	pid := runner.pid
	var fallbackProc *os.Process
	if runner.cmd != nil && runner.cmd.Process != nil {
		pid = runner.cmd.Process.Pid
		fallbackProc = runner.cmd.Process
	}
	runner.mu.Unlock()

	var ownedProc *os.Process
	if pid > 0 {
		t.Cleanup(func() {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Logf("busy-loop daemon %d main kill: %v", pid, err)
			}
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				t.Logf("busy-loop daemon process group %d kill: %v", pid, err)
			}
			if !waitForTestProcessGroupGone(pid) {
				t.Logf("busy-loop daemon process group %d still present after bounded cleanup", pid)
			}
			if ownedProc != nil {
				_ = ownedProc.Release()
			}
		})
	}

	if pid > 0 && marker != "" {
		if candidate, err := os.FindProcess(pid); err == nil {
			owned := false
			if candidate.Pid == pid && candidate.WithHandle(func(handle uintptr) {
				owned = processGroupMemberHoldsMarker(
					processGroupMemberIdentity{pid: pid, handle: int(handle)},
					marker,
				)
			}) == nil && owned {
				ownedProc = candidate
			} else {
				_ = candidate.Release()
			}
		}
	}
	if pid <= 0 || (ownedProc == nil && fallbackProc == nil) {
		t.Fatalf("daemon runner has no process handle for busy-loop cleanup")
	}
	return pid
}
