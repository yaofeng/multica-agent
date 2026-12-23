//go:build darwin

package web

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRestoreTerminalForegroundPreservesIgnoredSIGTTOU(t *testing.T) {
	original := signal.Ignored(syscall.SIGTTOU)
	t.Cleanup(func() {
		if original {
			signal.Ignore(syscall.SIGTTOU)
		} else {
			signal.Reset(syscall.SIGTTOU)
		}
	})
	signal.Ignore(syscall.SIGTTOU)
	// An invalid fd makes the ioctl fail after the terminal-setting path runs;
	// the important assertion is that the original ignored disposition survives.
	if err := restoreTerminalForeground(-1, 0); err == nil {
		t.Fatal("restoreTerminalForeground on invalid fd unexpectedly succeeded")
	}
	if !signal.Ignored(syscall.SIGTTOU) {
		t.Fatal("restoreTerminalForeground cleared the previously ignored SIGTTOU disposition")
	}
}

func TestRestoreTerminalForegroundSIGTTOURegistrationHelper(t *testing.T) {
	if os.Getenv("GATE_SIGTTOU_REGISTRATION_HELPER") != "1" {
		return
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTTOU)
	defer signal.Stop(ch)
	if err := restoreTerminalForeground(-1, 0); err == nil {
		fmt.Println("SIGTTOU_HELPER_BAD_IOCTL")
		os.Exit(2)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGTTOU); err != nil {
		fmt.Println("SIGTTOU_HELPER_KILL_FAILED")
		os.Exit(2)
	}
	select {
	case <-ch:
		fmt.Println("SIGTTOU_REGISTRATION_OK")
		os.Exit(0)
	case <-time.After(2 * time.Second):
		fmt.Println("SIGTTOU_HELPER_TIMEOUT")
		os.Exit(1)
	}
}

func TestRestoreTerminalForegroundPreservesSIGTTOURegistration(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestRestoreTerminalForegroundSIGTTOURegistrationHelper$", "-test.timeout=5s")
	cmd.Env = append(os.Environ(), "GATE_SIGTTOU_REGISTRATION_HELPER=1")
	done := make(chan []byte, 1)
	go func() {
		out, _ := cmd.CombinedOutput()
		done <- out
	}()
	select {
	case out := <-done:
		if !strings.Contains(string(out), "SIGTTOU_REGISTRATION_OK") {
			t.Fatalf("SIGTTOU registration was not preserved: %q", string(out))
		}
	case <-time.After(5 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("SIGTTOU registration lost; helper stopped or timed out")
	}
}
