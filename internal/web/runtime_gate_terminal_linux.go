//go:build linux && !mips && !mipsle && !mips64 && !mips64le && !ppc64 && !s390x

package web

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

// Linux kernel signal masks for the generic architectures use a [2]uint32
// sigset, matching runtime.sigprocmask's unsafe.Sizeof(*sigset) (8 bytes).
const (
	linuxSigBlock   = 0
	linuxSigSetmask = 2
)

type linuxSigset [2]uint32

// restoreTerminalForeground gives the terminal back to the caller's process
// group. The gate is now in a background process group, so the kernel checks
// SIGTTOU's kernel-level disposition before allowing TIOCSPGRP; os/signal's
// notification handler is not sufficient. Block SIGTTOU on this locked thread
// with rt_sigprocmask, call TIOCSPGRP with bounded EINTR retries, then restore
// the previous mask.
func restoreTerminalForeground(fd int, pgrp int32) error {
	runtime.LockOSThread()
	unlockThread := true
	defer func() {
		if unlockThread {
			runtime.UnlockOSThread()
		}
	}()

	sig := uint(syscall.SIGTTOU)
	if sig == 0 || sig > 64 {
		return fmt.Errorf("invalid SIGTTOU number %d", sig)
	}
	var block linuxSigset
	block[(sig-1)/32] |= 1 << ((sig - 1) & 31)
	var saved linuxSigset
	if errno := rtSigprocmask(linuxSigBlock, &block, &saved); errno != 0 {
		return fmt.Errorf("block SIGTTOU: %w", errno)
	}
	ioctlErr := setTerminalForegroundPgrp(fd, pgrp)
	if errno := rtSigprocmask(linuxSigSetmask, &saved, nil); errno != 0 {
		// Do not return a thread with a polluted signal mask to the Go runtime.
		unlockThread = false
		return fmt.Errorf("restore signal mask: %w", errno)
	}
	return ioctlErr
}

func rtSigprocmask(how int, set, old *linuxSigset) syscall.Errno {
	_, _, errno := syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK,
		uintptr(how),
		uintptr(unsafe.Pointer(set)),
		uintptr(unsafe.Pointer(old)),
		unsafe.Sizeof(linuxSigset{}),
		0, 0)
	return errno
}
