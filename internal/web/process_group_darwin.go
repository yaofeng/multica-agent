//go:build darwin

package web

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

func processGroupOwned(pid int, markerPath string) bool {
	if pid <= 0 || markerPath == "" {
		return false
	}
	target, err := os.Stat(markerPath)
	if err != nil {
		return false
	}
	out, err := exec.Command("/bin/ps", "-axo", "pid=,pgid=").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		member, err1 := strconv.Atoi(fields[0])
		pgrp, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || pgrp != pid || member <= 0 {
			continue
		}
		if darwinProcessHoldsFile(member, markerPath, target) {
			return true
		}
	}
	return false
}

func darwinProcessHoldsFile(pid int, markerPath string, target os.FileInfo) bool {
	out, err := exec.Command("/usr/sbin/lsof", "-p", strconv.Itoa(pid), "-Fn").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "n") {
			continue
		}
		path := strings.TrimPrefix(line, "n")
		if filepath.Base(path) != filepath.Base(markerPath) {
			continue
		}
		info, err := os.Stat(path)
		if err == nil && os.SameFile(target, info) {
			return true
		}
	}
	return false
}
