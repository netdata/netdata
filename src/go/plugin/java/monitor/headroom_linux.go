// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"fmt"
	"math"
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
	// Only the root of a namespace has limits.
	_, err := os.Stat(filepath.Join(cgroupRoot, "memory.max"))
	return errors.Is(err, os.ErrNotExist) || cgroupHasHeadroom(cgroupRoot)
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
	maximum, err := readMemory(dir, "memory.max")
	if err != nil {
		return false
	}
	// Above this one, the kernel slows the process down until it hardly runs.
	high, err := readMemory(dir, "memory.high")
	if err != nil {
		return false
	}
	limit := min(maximum, high)
	if limit == unlimited {
		return true
	}
	used, err := readMemory(dir, "memory.current")
	return err == nil && used < limit && limit-used >= minimumFree
}

const unlimited = math.MaxUint64

func readMemory(dir, name string) (uint64, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return 0, err
	}
	value := strings.TrimSpace(string(data))
	if value == "max" {
		return unlimited, nil
	}
	return strconv.ParseUint(value, 10, 64)
}
