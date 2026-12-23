//go:build darwin

package web

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"unsafe"
)

func openTestPTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	ioctl := func(req uintptr, arg uintptr) error {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), req, arg); errno != 0 {
			return errno
		}
		return nil
	}
	if err := ioctl(syscall.TIOCPTYGRANT, 0); err != nil {
		_ = master.Close()
		t.Fatalf("TIOCPTYGRANT: %v", err)
	}
	if err := ioctl(syscall.TIOCPTYUNLK, 0); err != nil {
		_ = master.Close()
		t.Fatalf("TIOCPTYUNLK: %v", err)
	}
	var nameBuf [128]byte
	if err := ioctl(syscall.TIOCPTYGNAME, uintptr(unsafe.Pointer(&nameBuf[0]))); err != nil {
		_ = master.Close()
		t.Fatalf("TIOCPTYGNAME: %v", err)
	}
	end := bytes.IndexByte(nameBuf[:], 0)
	if end <= 0 {
		_ = master.Close()
		t.Fatal("empty pty name")
	}
	slave, err := os.OpenFile(string(nameBuf[:end]), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		t.Fatalf("open pty slave: %v", err)
	}
	t.Cleanup(func() {
		_ = slave.Close()
		_ = master.Close()
	})
	return master, slave
}
