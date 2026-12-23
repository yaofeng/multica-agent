//go:build darwin

package web

import (
	"fmt"
	"runtime"
	"syscall"
	"unsafe"
)

const (
	darwinSigBlock   = 1
	darwinSigSetmask = 3
)

// restoreTerminalForeground hands the terminal back to the caller's process
// group while the gate is in a background process group. Blocking SIGTTOU on
// the locked thread satisfies the kernel's background-TTY check without
// changing the process-global signal disposition or any other os/signal
// registrations for SIGTTOU, then the original thread mask is restored.
func restoreTerminalForeground(fd int, pgrp int32) error {
	runtime.LockOSThread()
	unlockThread := true
	defer func() {
		if unlockThread {
			runtime.UnlockOSThread()
		}
	}()
	sig := uint(syscall.SIGTTOU)
	if sig == 0 || sig > 32 {
		return fmt.Errorf("invalid SIGTTOU number %d", sig)
	}
	var block uint32 = 1 << (sig - 1)
	var saved uint32
	if errno := darwinSigprocmask(darwinSigBlock, &block, &saved); errno != 0 {
		return fmt.Errorf("block SIGTTOU: %w", errno)
	}
	ioctlErr := setTerminalForegroundPgrp(fd, pgrp)
	if errno := darwinSigprocmask(darwinSigSetmask, &saved, nil); errno != 0 {
		// Do not return a thread with a polluted signal mask to the Go runtime.
		unlockThread = false
		return fmt.Errorf("restore signal mask: %w", errno)
	}
	return ioctlErr
}

func darwinSigprocmask(how int, set, old *uint32) syscall.Errno {
	_, _, errno := syscall.Syscall(syscall.SYS_SIGPROCMASK,
		uintptr(how),
		uintptr(unsafe.Pointer(set)),
		uintptr(unsafe.Pointer(old)))
	return errno
}
