package web

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestDrainPTYOutputBeforeCloseWaitsForReaderAndBoundsWait(t *testing.T) {
	t.Run("waits for reader before closing master", func(t *testing.T) {
		master, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := writer.WriteString("tail-output"); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		readDone := make(chan struct{})
		var output string
		go func() {
			defer close(readDone)
			time.Sleep(50 * time.Millisecond)
			data, _ := io.ReadAll(master)
			output = string(data)
		}()
		if !drainPTYOutputBeforeClose(master, readDone, time.Second) {
			t.Fatal("drainPTYOutputBeforeClose reported timeout while reader finished before bound")
		}
		if output != "tail-output" {
			t.Fatalf("drained output = %q, want tail-output", output)
		}
	})

	t.Run("closes master after bounded wait", func(t *testing.T) {
		master, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		readDone := make(chan struct{})
		started := time.Now()
		if drainPTYOutputBeforeClose(master, readDone, 50*time.Millisecond) {
			t.Fatal("drainPTYOutputBeforeClose reported drain while reader was still blocked")
		}
		if elapsed := time.Since(started); elapsed > time.Second {
			t.Fatalf("drainPTYOutputBeforeClose took %v, want bounded close", elapsed)
		}
	})
}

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

const ptyDrainTimeout = 500 * time.Millisecond

// drainPTYOutputBeforeClose waits a bounded time for the master reader to
// finish so output written before child exit is not lost, then closes master.
// It reports whether the reader finished before the close.
func drainPTYOutputBeforeClose(master *os.File, readDone <-chan struct{}, timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-readDone:
		_ = master.Close()
		return true
	case <-timer.C:
	}
	_ = master.Close()
	return false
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
	closeMaster := func() {
		if drainPTYOutputBeforeClose(master, readDone, ptyDrainTimeout) {
			return
		}
		select {
		case <-readDone:
		case <-time.After(ptyDrainTimeout):
		}
	}
	if len(input) > 0 {
		if _, err := master.Write(input); err != nil {
			_ = cmd.Process.Kill()
			closeMaster()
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
		select {
		case waitErr = <-waitCh:
		case <-time.After(2 * time.Second):
			waitErr = errors.New("timed out waiting for pty process")
		}
	}
	closeMaster()
	mu.Lock()
	text := output.String()
	mu.Unlock()
	return text, waitErr, timedOut
}
