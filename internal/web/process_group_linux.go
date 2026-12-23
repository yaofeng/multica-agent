//go:build linux

package web

import (
	"bytes"
	"fmt"
	"os"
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
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		member, err := strconv.Atoi(entry.Name())
		if err != nil || member <= 0 {
			continue
		}
		if linuxProcessGroup(member) != pid {
			continue
		}
		fdDir := fmt.Sprintf("/proc/%d/fd", member)
		fds, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(fdDir + "/" + fd.Name())
			if err != nil || filepath.Base(link) != filepath.Base(markerPath) {
				continue
			}
			info, err := os.Stat(link)
			if err == nil && os.SameFile(target, info) {
				return true
			}
		}
	}
	return false
}

func linuxProcessGroup(pid int) int {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0
	}
	// Process name may contain spaces or parentheses; fields after the last
	// ')' are: state ppid pgrp ...
	end := bytes.LastIndexByte(raw, ')')
	if end < 0 || end+2 >= len(raw) {
		return 0
	}
	fields := strings.Fields(string(raw[end+2:]))
	if len(fields) < 3 {
		return 0
	}
	pgrp, _ := strconv.Atoi(fields[2])
	return pgrp
}
