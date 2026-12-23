//go:build !linux || mips || mipsle || mips64 || mips64le || ppc64 || s390x

package web

// restoreTerminalForeground falls back to a bounded ioctl on platforms where
// the Linux generic sigset layout/raw rt_sigprocmask path does not apply.
func restoreTerminalForeground(fd int, pgrp int32) error {
	return setTerminalForegroundPgrp(fd, pgrp)
}
