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

// processGroupMemberIdentity is a kernel-held identity for one process-group
// member (a pidfd on Linux). It is only ever used to signal that exact member;
// numeric PIDs are never used as a fallback after the main process is reaped.
type processGroupMemberIdentity struct {
	pid    int
	handle int
}

var errProcessGroupIdentityUnavailable = errors.New("process member identity unavailable")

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

	listMembers    func(pid int) ([]int, error)
	openIdentity   func(pid int) (processGroupMemberIdentity, error)
	memberOwned    func(identity processGroupMemberIdentity, marker string) bool
	signalIdentity func(identity processGroupMemberIdentity, sig syscall.Signal) error
	closeIdentity  func(identity processGroupMemberIdentity)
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
		listMembers:    listProcessGroupMembers,
		openIdentity:   openProcessGroupMemberIdentity,
		memberOwned:    processGroupMemberHoldsMarker,
		signalIdentity: signalProcessGroupMember,
		closeIdentity:  closeProcessGroupMemberIdentity,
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
	if ops.listMembers == nil {
		ops.listMembers = defaults.listMembers
	}
	if ops.openIdentity == nil {
		ops.openIdentity = defaults.openIdentity
	}
	if ops.memberOwned == nil {
		ops.memberOwned = defaults.memberOwned
	}
	if ops.signalIdentity == nil {
		ops.signalIdentity = defaults.signalIdentity
	}
	if ops.closeIdentity == nil {
		ops.closeIdentity = defaults.closeIdentity
	}
	return ops
}

// signalOwnedProcessGroup signals -pid only while the main process has not
// been reaped yet, when the group is proven to still belong to this service
// generation. It returns false without signalling when the group is absent,
// unproven, or the signal failed.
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

// cleanupProcessGroup verifies and cleans a daemon process group after the
// main process has been reaped. Numeric PGID signals are never sent here: each
// member must first be pinned to a kernel-held identity, that identity must be
// proven to hold this generation's marker open object, and only then is that
// individual identity signalled. A missing group is complete cleanup; missing
// identities, failed proof, or a member vanishing before its signal return
// ErrDaemonGroupUnconfirmed without sending any numeric group signal.
func cleanupProcessGroup(identity processGroupIdentity, deadline time.Time, ops processGroupOps) error {
	if identity.pid <= 0 {
		return nil
	}
	ops = ops.withDefaults()
	if deadline.IsZero() {
		deadline = time.Now().Add(500 * time.Millisecond)
	}
	for {
		if !ops.probe(identity.pid) {
			return nil
		}
		members, err := ops.listMembers(identity.pid)
		if err != nil || len(members) == 0 {
			return ErrDaemonGroupUnconfirmed
		}
		identities := make([]processGroupMemberIdentity, 0, len(members))
		closeAll := func() {
			for _, id := range identities {
				ops.closeIdentity(id)
			}
		}
		for _, member := range members {
			if member <= 0 {
				closeAll()
				return ErrDaemonGroupUnconfirmed
			}
			id, err := ops.openIdentity(member)
			if err != nil {
				closeAll()
				return ErrDaemonGroupUnconfirmed
			}
			identities = append(identities, id)
		}
		proven := true
		for _, id := range identities {
			if !ops.memberOwned(id, identity.marker) {
				proven = false
				break
			}
		}
		if !proven {
			closeAll()
			return ErrDaemonGroupUnconfirmed
		}
		vanished := false
		for _, id := range identities {
			err := ops.signalIdentity(id, syscall.SIGKILL)
			if err == nil {
				continue
			}
			if errors.Is(err, syscall.ESRCH) {
				vanished = true
				continue
			}
			closeAll()
			return ErrDaemonGroupUnconfirmed
		}
		closeAll()
		if !ops.probe(identity.pid) {
			return nil
		}
		if vanished {
			return ErrDaemonGroupUnconfirmed
		}
		if !time.Now().Before(deadline) {
			return ErrDaemonGroupUnconfirmed
		}
		time.Sleep(10 * time.Millisecond)
	}
}
