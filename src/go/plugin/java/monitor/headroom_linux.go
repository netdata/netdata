// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const cgroupfsRoot = "/sys/fs/cgroup"

// A point-in-time eligibility floor in bytes. The agent can consume more than
// this after load, and concurrent applications can use the same headroom.
const minimumFree = 96 << 20

// hasHeadroom checks the host and every memory limit enclosing the process.
// Unreadable or unexpected values count as no headroom.
func hasHeadroom(procRoot, cgroupRoot string, pid int) bool {
	if !hostHasHeadroom(procRoot) {
		return false
	}
	group, ok := cgroupPath(procRoot, pid)
	if !ok {
		return false
	}
	for ; group != "/"; group = filepath.Dir(group) {
		if !cgroupHasHeadroom(filepath.Join(cgroupRoot, group)) {
			return false
		}
	}
	return true
}

func hostHasHeadroom(procRoot string) bool {
	meminfo, err := os.ReadFile(filepath.Join(procRoot, "meminfo"))
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(meminfo), "\n") {
		if !strings.HasPrefix(line, "MemAvailable:") {
			continue
		}
		var availableKB uint64
		_, err := fmt.Sscanf(line, "MemAvailable: %d kB", &availableKB)
		return err == nil && availableKB >= minimumFree/1024
	}
	return false
}

// cgroupPath returns the cgroup v2 path of a process. Supported hosts have no other hierarchy.
func cgroupPath(procRoot string, pid int) (string, bool) {
	data, err := os.ReadFile(filepath.Join(procRoot, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", false
	}
	path, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), "0::")
	if !ok || !filepath.IsAbs(path) || strings.Contains(path, "\n") || filepath.Clean(path) != path {
		return "", false
	}
	return path, true
}

func cgroupHasHeadroom(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return false
	}
	maximum := strings.TrimSpace(string(data))
	if maximum == "max" {
		return true
	}
	limit, err := strconv.ParseUint(maximum, 10, 64)
	if err != nil {
		return false
	}
	data, err = os.ReadFile(filepath.Join(dir, "memory.current"))
	if err != nil {
		return false
	}
	used, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	return err == nil && used < limit && limit-used >= minimumFree
}
