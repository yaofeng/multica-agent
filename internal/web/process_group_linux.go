//go:build linux

package web

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

func processGroupOwned(pid int, markerPath string) bool {
	if pid <= 0 || markerPath == "" {
		return false
	}
	target, err := os.Stat(markerPath)
	if err != nil {
		return false
	}
	members, err := listProcessGroupMembers(pid)
	if err != nil {
		return false
	}
	for _, member := range members {
		if linuxProcessHoldsOpenObject(member, target) {
			return true
		}
	}
	return false
}

func listProcessGroupMembers(pid int) ([]int, error) {
	if pid <= 0 {
		return nil, fmt.Errorf("%w: invalid process group %d", errProcessGroupIdentityUnavailable, pid)
	}
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	members := make([]int, 0)
	for _, entry := range entries {
		member, err := strconv.Atoi(entry.Name())
		if err != nil || member <= 0 {
			continue
		}
		pgrp, state, ok := linuxProcessGroupState(member)
		if ok && pgrp == pid && state != 'Z' && state != 'X' && state != 'x' {
			members = append(members, member)
		}
	}
	return members, nil
}

func openProcessGroupMemberIdentity(pid int) (processGroupMemberIdentity, error) {
	if pid <= 0 {
		return processGroupMemberIdentity{}, syscall.EINVAL
	}
	fd, _, errno := syscall.Syscall(linuxPidfdOpenTrap(), uintptr(pid), 0, 0)
	if errno != 0 {
		return processGroupMemberIdentity{}, errno
	}
	return processGroupMemberIdentity{pid: pid, handle: int(fd), native: true}, nil
}

func processGroupMemberHoldsMarker(identity processGroupMemberIdentity, markerPath string) bool {
	if identity.pid <= 0 || identity.handle < 0 || markerPath == "" {
		return false
	}
	target, err := os.Stat(markerPath)
	if err != nil {
		return false
	}
	return linuxProcessHoldsOpenObject(identity.pid, target)
}

// linuxProcessHoldsOpenObject checks each open descriptor's object identity
// through stat(/proc/<pid>/fd/<n>), not the readlink path string, so replacing
// a path with another file does not fake ownership.
func linuxProcessHoldsOpenObject(pid int, target os.FileInfo) bool {
	fdDir := fmt.Sprintf("/proc/%d/fd", pid)
	fds, err := os.ReadDir(fdDir)
	if err != nil {
		return false
	}
	for _, fd := range fds {
		info, err := os.Stat(fdDir + "/" + fd.Name())
		if err == nil && os.SameFile(target, info) {
			return true
		}
	}
	return false
}

func signalProcessGroupMember(identity processGroupMemberIdentity, sig syscall.Signal) error {
	if identity.handle < 0 {
		return syscall.EBADF
	}
	_, _, errno := syscall.Syscall6(linuxPidfdSendSignalTrap(), uintptr(identity.handle), uintptr(sig), 0, 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func waitProcessGroupIdentityExit(identity processGroupMemberIdentity) (bool, error) {
	if !identity.native || identity.handle < 0 {
		return false, errProcessGroupIdentityUnavailable
	}
	fd := identity.handle
	for {
		var readfds syscall.FdSet
		word := fd / 64
		if word < 0 || word >= len(readfds.Bits) {
			return false, nil
		}
		readfds.Bits[word] |= 1 << (uint(fd) % 64)
		n, err := syscall.Select(fd+1, &readfds, nil, nil, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return false, err
		}
		return n > 0, nil
	}
}

func closeProcessGroupMemberIdentity(identity processGroupMemberIdentity) {
	if identity.handle >= 0 {
		_ = syscall.Close(identity.handle)
	}
}

func linuxPidfdOpenTrap() uintptr {
	switch runtime.GOARCH {
	case "mips", "mipsle":
		return 4434
	case "mips64", "mips64le":
		return 5434
	default:
		return 434
	}
}

func linuxPidfdSendSignalTrap() uintptr {
	switch runtime.GOARCH {
	case "mips", "mipsle":
		return 4424
	case "mips64", "mips64le":
		return 5424
	default:
		return 424
	}
}

func linuxProcessGroup(pid int) int {
	pgrp, _, ok := linuxProcessGroupState(pid)
	if !ok {
		return 0
	}
	return pgrp
}

func linuxProcessGroupState(pid int) (int, byte, bool) {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, false
	}
	// Process name may contain spaces or parentheses; fields after the last
	// ')' are: state ppid pgrp ...
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 || end+2 >= len(raw) {
		return 0, 0, false
	}
	fields := strings.Fields(string(raw[end+2:]))
	if len(fields) < 3 || len(fields[0]) == 0 {
		return 0, 0, false
	}
	pgrp, _ := strconv.Atoi(fields[2])
	return pgrp, fields[0][0], true
}
