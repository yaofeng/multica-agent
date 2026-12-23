//go:build (!linux || mips || mipsle || mips64 || mips64le || ppc64 || s390x) && !darwin

package web

import (
	"os/signal"
	"syscall"
)

// restoreTerminalForeground falls back to a bounded ioctl on platforms where
// the Linux generic sigset layout/raw rt_sigprocmask path does not apply.
//
// The fallback toggles the process-global SIGTTOU disposition through
// os/signal. It saves whether SIGTTOU was already ignored and restores that
// state (Reset to default only when it was not ignored), and it does not
// install a notification channel. os/signal cannot enumerate or restore other
// channel registrations for the same signal, so this path is only safe for a
// standalone legacy CLI process (tini -> runtime-gate) that owns its signal
// state; an embedding Go process with its own SIGTTOU registrations must not
// rely on this fallback. Linux and Darwin use per-thread masking instead and
// leave process-global signal registrations untouched.
func restoreTerminalForeground(fd int, pgrp int32) error {
	wasIgnored := signal.Ignored(syscall.SIGTTOU)
	signal.Ignore(syscall.SIGTTOU)
	err := setTerminalForegroundPgrp(fd, pgrp)
	if !wasIgnored {
		signal.Reset(syscall.SIGTTOU)
	}
	return err
}
