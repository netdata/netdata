// SPDX-License-Identifier: GPL-3.0-or-later

// Package procfs reads the boot and process identity that java.plugin and its
// helper must agree on.
package procfs

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Root is where Linux mounts procfs. Tests use a directory of their own.
const Root = "/proc"

// BootIDLength is the size of the UUID text that identifies a boot.
const BootIDLength = 36

// ErrExited reports a process that has exited but still has a procfs entry.
var ErrExited = errors.New("process exited")

// BootID returns the identity of the running kernel.
func BootID(root string) (string, error) {
	data, err := os.ReadFile(filepath.Join(root, "sys/kernel/random/boot_id"))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if len(id) != BootIDLength {
		return "", errors.New("invalid Linux boot identity")
	}
	return id, nil
}

// StartTime returns the birth ticks that distinguish a process from another one
// reusing its PID. A missing entry retains os.ErrNotExist.
func StartTime(root string, pid int) (uint64, error) {
	stat, err := os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	return parseStartTime(string(stat))
}

func parseStartTime(stat string) (uint64, error) {
	// The command name is the only field that can contain spaces and parentheses.
	end := strings.LastIndex(stat, ") ")
	if end < 0 {
		return 0, errors.New("invalid process stat")
	}
	const (
		state     = 0
		startTime = 19
	)
	fields := strings.Fields(stat[end+2:])
	if len(fields) <= startTime {
		return 0, errors.New("short process stat")
	}
	switch fields[state] {
	case "Z", "X", "x":
		return 0, ErrExited
	}
	return strconv.ParseUint(fields[startTime], 10, 64)
}
