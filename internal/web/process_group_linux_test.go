//go:build linux

package web

import (
	"errors"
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

func startReapedGroupWithMember(t *testing.T, markerFile *os.File) (int, int, processGroupMemberIdentity) {
	t.Helper()
	pidPath := filepath.Join(t.TempDir(), "member.pid")
	script := `sleep 30 </dev/null >/dev/null 2>&1 & echo $! > "$1"; exit 0`
	if markerFile != nil {
		script = `sleep 30 3<&3 </dev/null >/dev/null 2>&1 & echo $! > "$1"; exit 0`
	}
	cmd := exec.Command("/bin/sh", "-c", script, "sh", pidPath)
	if markerFile != nil {
		cmd.ExtraFiles = []*os.File{markerFile}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	groupPID := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatalf("group leader wait: %v", err)
	}
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	memberPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || memberPID <= 0 {
		t.Fatalf("member pid = %q err=%v", raw, err)
	}
	memberIdentity, err := openProcessGroupMemberIdentity(memberPID)
	if err != nil {
		t.Fatalf("open member %d pidfd immediately after discovery: %v", memberPID, err)
	}
	t.Cleanup(func() {
		_ = signalProcessGroupMember(memberIdentity, syscall.SIGKILL)
		closeProcessGroupMemberIdentity(memberIdentity)
	})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pgrp, state, ok := linuxProcessGroupState(memberPID)
		if ok && pgrp == groupPID && state != 'Z' && state != 'X' && state != 'x' {
			return groupPID, memberPID, memberIdentity
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("member %d did not join and run in reaped leader group %d", memberPID, groupPID)
	return 0, 0, processGroupMemberIdentity{}
}

func linuxPidfdExited(t *testing.T, identity processGroupMemberIdentity) bool {
	t.Helper()
	if identity.handle < 0 {
		t.Fatalf("invalid pidfd identity: %+v", identity)
	}
	fd := identity.handle
	word := fd / 64
	var readfds syscall.FdSet
	if word < 0 || word >= len(readfds.Bits) {
		t.Fatalf("pidfd %d does not fit select fd set", fd)
	}
	for {
		var set syscall.FdSet
		set.Bits[word] |= 1 << (uint(fd) % 64)
		timeout := syscall.Timeval{}
		n, err := syscall.Select(fd+1, &set, nil, nil, &timeout)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			t.Fatalf("select on held pidfd %d: %v", fd, err)
		}
		return n > 0
	}
}

func TestCleanupProcessGroupLinuxKillsOwnedMemberThroughPidfdAfterReap(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "group-marker")
	if err := os.WriteFile(markerPath, []byte("synthetic-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	markerFile, err := os.Open(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	groupPID, memberPID, memberIdentity := startReapedGroupWithMember(t, markerFile)
	_ = markerFile.Close()
	target, err := os.Stat(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if linuxProcessHoldsOpenObject(memberPID, target) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !linuxProcessHoldsOpenObject(memberPID, target) {
		t.Fatalf("member %d did not hold marker open object", memberPID)
	}
	if err := cleanupProcessGroup(processGroupIdentity{pid: groupPID, marker: markerPath}, time.Now().Add(2*time.Second), defaultProcessGroupOps()); err != nil {
		t.Fatalf("cleanup owned group: %v", err)
	}
	waitForTestCondition(t, 2*time.Second, "owned member exit", func() bool {
		return linuxPidfdExited(t, memberIdentity)
	})
}

func TestCleanupProcessGroupLinuxUnprovenGroupReceivesNoSignalAfterReap(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "group-marker")
	if err := os.WriteFile(markerPath, []byte("synthetic-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	groupPID, memberPID, memberIdentity := startReapedGroupWithMember(t, nil)
	if pgrp, state, ok := linuxProcessGroupState(memberPID); !ok || pgrp != groupPID || state == 'Z' || state == 'X' || state == 'x' {
		t.Fatalf("member %d not running before cleanup: pgrp=%d state=%q ok=%v", memberPID, pgrp, state, ok)
	}
	ops := defaultProcessGroupOps()
	origMemberOwned := ops.memberOwned
	var proofMu sync.Mutex
	proofCalls := 0
	var proofMember int
	ops.memberOwned = func(identity processGroupMemberIdentity, marker string) bool {
		proofMu.Lock()
		proofCalls++
		proofMember = identity.pid
		proofMu.Unlock()
		return origMemberOwned(identity, marker)
	}
	err := cleanupProcessGroup(processGroupIdentity{pid: groupPID, marker: markerPath}, time.Now().Add(200*time.Millisecond), ops)
	if err != ErrDaemonGroupUnconfirmed {
		t.Fatalf("unproven group cleanup err=%v, want bare ErrDaemonGroupUnconfirmed", err)
	}
	if errors.Is(err, syscall.EPERM) {
		t.Fatalf("unproven group cleanup err=%v unexpectedly carries EPERM", err)
	}
	proofMu.Lock()
	calls, checkedPID := proofCalls, proofMember
	proofMu.Unlock()
	if calls == 0 || checkedPID != memberPID {
		t.Fatalf("ownership proof calls=%d member=%d, want check of member %d", calls, checkedPID, memberPID)
	}
	if linuxPidfdExited(t, memberIdentity) {
		t.Fatalf("unproven member %d exited after cleanup", memberPID)
	}
	if err := signalProcessGroupMember(memberIdentity, 0); err != nil {
		t.Fatalf("held pidfd reports unproven member %d not alive: %v", memberPID, err)
	}
}

func TestProcessGroupProbeLinuxHeldMainPidfdSeesDisappearedGroup(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "sleep 0.05 & wait; exit 0")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	groupPID := cmd.Process.Pid
	ops := defaultProcessGroupOps()
	identity, err := ops.openIdentity(groupPID)
	if err != nil {
		_ = cmd.Process.Kill()
		_, _ = cmd.Process.Wait()
		t.Fatalf("open main pidfd: %v", err)
	}
	defer ops.closeIdentity(identity)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("wait main process: %v", err)
	}
	if ops.probe(groupPID) {
		t.Fatalf("probe reported group %d present after all members exited while holding main pidfd", groupPID)
	}
}
