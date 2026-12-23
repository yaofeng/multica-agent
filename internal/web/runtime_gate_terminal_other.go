//go:build !linux || mips || mipsle || mips64 || mips64le || ppc64 || s390x

package web

import (
	"os"
	"os/signal"
	"syscall"
)

// restoreTerminalForeground falls back to a bounded ioctl on platforms where
// the Linux generic sigset layout/raw rt_sigprocmask path does not apply.
// The gate is in a background process group, so catch SIGTTOU while handing
// the terminal back to the caller's process group. On Darwin a caught SIGTTOU
// makes TIOCSPGRP fail with EIO, so also ignore it at the kernel level for the
// duration of the bounded call.
func restoreTerminalForeground(fd int, pgrp int32) error {
	ttou := make(chan os.Signal, 1)
	signal.Notify(ttou, syscall.SIGTTOU)
	signal.Ignore(syscall.SIGTTOU)
	defer signal.Reset(syscall.SIGTTOU)
	return setTerminalForegroundPgrp(fd, pgrp)
}
