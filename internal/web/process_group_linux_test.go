//go:build linux

package web

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func startReapedGroupWithMember(t *testing.T, markerFile *os.File) (int, int) {
	t.Helper()
	pidPath := filepath.Join(t.TempDir(), "member.pid")
	cmd := exec.Command("/bin/sh", "-c", `sleep 30 3<&3 </dev/null >/dev/null 2>&1 & echo $! > "$1"; exit 0`, "sh", pidPath)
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
	t.Cleanup(func() {
		_ = syscall.Kill(-groupPID, syscall.SIGKILL)
	})
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	memberPID, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || memberPID <= 0 {
		t.Fatalf("member pid = %q err=%v", raw, err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if linuxProcessGroup(memberPID) == groupPID {
			return groupPID, memberPID
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("member %d did not join reaped leader group %d", memberPID, groupPID)
	return 0, 0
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
	groupPID, memberPID := startReapedGroupWithMember(t, markerFile)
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
	if err := syscall.Kill(memberPID, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("owned member %d still alive after cleanup: %v", memberPID, err)
	}
}

func TestCleanupProcessGroupLinuxUnprovenGroupReceivesNoSignalAfterReap(t *testing.T) {
	markerPath := filepath.Join(t.TempDir(), "group-marker")
	if err := os.WriteFile(markerPath, []byte("synthetic-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	groupPID, memberPID := startReapedGroupWithMember(t, nil)
	err := cleanupProcessGroup(processGroupIdentity{pid: groupPID, marker: markerPath}, time.Now().Add(200*time.Millisecond), defaultProcessGroupOps())
	if !errors.Is(err, ErrDaemonGroupUnconfirmed) {
		t.Fatalf("unproven group cleanup err=%v, want ErrDaemonGroupUnconfirmed", err)
	}
	if err := syscall.Kill(memberPID, 0); err != nil {
		t.Fatalf("unproven member %d was signalled: %v", memberPID, err)
	}
}
