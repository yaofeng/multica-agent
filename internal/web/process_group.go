package web

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type processGroupIdentity struct {
	pid    int
	marker string
}

// createDaemonGroupIdentity creates a private file passed to the daemon as an
// inherited descriptor. Descendants keep the descriptor open; cleanup uses it
// to prove that a still-existing process group belongs to this generation
// before ever signalling -pid. A failure returns an empty path/file and
// cleanup will safely fall back to probe-only.
func createDaemonGroupIdentity() (string, *os.File) {
	token, err := randomToken()
	if err != nil || token == "" {
		return "", nil
	}
	path := filepath.Join(os.TempDir(), "multica-daemon-group-"+token)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil
	}
	if _, err := fmt.Fprintln(file, token); err != nil {
		_ = file.Close()
		_ = os.Remove(path)
		return "", nil
	}
	return path, file
}

func removeDaemonGroupIdentity(path string) {
	if path != "" {
		_ = os.Remove(path)
	}
}

// processGroupOps isolates process-group probing, ownership proof and
// signalling so tests can simulate a reused group ID without touching real
// processes.
type processGroupOps struct {
	probe  func(pid int) bool
	owned  func(pid int, marker string) bool
	signal func(pid int, sig syscall.Signal) error
}

func defaultProcessGroupOps() processGroupOps {
	return processGroupOps{
		probe: func(pid int) bool {
			err := syscall.Kill(-pid, 0)
			return err != syscall.ESRCH
		},
		owned: processGroupOwned,
		signal: func(pid int, sig syscall.Signal) error {
			return syscall.Kill(-pid, sig)
		},
	}
}

func (ops processGroupOps) withDefaults() processGroupOps {
	defaults := defaultProcessGroupOps()
	if ops.probe == nil {
		ops.probe = defaults.probe
	}
	if ops.owned == nil {
		ops.owned = defaults.owned
	}
	if ops.signal == nil {
		ops.signal = defaults.signal
	}
	return ops
}

// signalOwnedProcessGroup signals -pid only when the group is proven to still
// belong to this service generation. It returns false without signalling when
// the group is absent, unproven, or the signal failed.
func signalOwnedProcessGroup(identity processGroupIdentity, sig syscall.Signal, ops processGroupOps) bool {
	if identity.pid <= 0 {
		return false
	}
	ops = ops.withDefaults()
	if !ops.owned(identity.pid, identity.marker) {
		return false
	}
	err := ops.signal(identity.pid, sig)
	return err == nil || errors.Is(err, syscall.ESRCH)
}

// cleanupProcessGroup verifies and cleans a daemon process group. After the
// main process exits, -pid may have been recycled into an unrelated group, so
// signals are sent only when ownership is proven by identity.marker. A missing
// group is complete cleanup; a still-existing unproven group returns
// ErrDaemonGroupUnconfirmed without sending any signal.
func cleanupProcessGroup(identity processGroupIdentity, deadline time.Time, ops processGroupOps) error {
	if identity.pid <= 0 {
		return nil
	}
	ops = ops.withDefaults()
	if deadline.IsZero() {
		deadline = time.Now().Add(500 * time.Millisecond)
	}
	if !ops.probe(identity.pid) {
		return nil
	}
	if !ops.owned(identity.pid, identity.marker) {
		return ErrDaemonGroupUnconfirmed
	}
	if err := ops.signal(identity.pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return ErrDaemonGroupUnconfirmed
	}
	for {
		if !ops.probe(identity.pid) {
			return nil
		}
		if !time.Now().Before(deadline) {
			return ErrDaemonGroupUnconfirmed
		}
		time.Sleep(10 * time.Millisecond)
	}
}
