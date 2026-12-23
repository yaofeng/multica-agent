package web

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

func startPTYTestProcess(t *testing.T, exe string, args []string, env []string) (*os.File, *exec.Cmd) {
	t.Helper()
	master, slave := openTestPTY(t)
	cmd := exec.Command(exe, args...)
	cmd.Env = env
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err := cmd.Start(); err != nil {
		_ = slave.Close()
		_ = master.Close()
		t.Fatalf("start pty process: %v", err)
	}
	_ = slave.Close()
	return master, cmd
}

func runPTYTestProcess(t *testing.T, master *os.File, cmd *exec.Cmd, input []byte, timeout time.Duration) (string, error, bool) {
	t.Helper()
	var mu sync.Mutex
	var output bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 4096)
		for {
			n, err := master.Read(buf)
			if n > 0 {
				mu.Lock()
				output.Write(buf[:n])
				mu.Unlock()
			}
			if err != nil {
				return
			}
		}
	}()
	if len(input) > 0 {
		if _, err := master.Write(input); err != nil {
			_ = cmd.Process.Kill()
			_ = master.Close()
			<-readDone
			return "", err, false
		}
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	var waitErr error
	timedOut := false
	select {
	case waitErr = <-waitCh:
	case <-time.After(timeout):
		timedOut = true
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Process.Kill()
		_ = master.Close()
		select {
		case waitErr = <-waitCh:
		case <-time.After(2 * time.Second):
			waitErr = errors.New("timed out waiting for pty process")
		}
	}
	_ = master.Close()
	select {
	case <-readDone:
	case <-time.After(500 * time.Millisecond):
	}
	mu.Lock()
	text := output.String()
	mu.Unlock()
	return text, waitErr, timedOut
}
