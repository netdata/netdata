// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// A point-in-time eligibility floor. The agent can consume more than this
// after load, and concurrent applications can use the same headroom.
const minimumFree = 96 << 20

func headroom(proc, cgroups string, pid int) bool {
	mem, err := os.ReadFile(filepath.Join(proc, "meminfo"))
	if err != nil {
		return false
	}
	var available uint64
	for line := range strings.SplitSeq(string(mem), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			if _, err := fmt.Sscanf(line, "MemAvailable: %d kB", &available); err != nil {
				return false
			}
			break
		}
	}
	if available < minimumFree/1024 {
		return false
	}
	// Supported hosts use cgroup v2. Check every enclosing memory limit.
	data, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return false
	}
	path, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), "0::")
	if !ok || !filepath.IsAbs(path) || strings.Contains(path, "\n") || filepath.Clean(path) != path {
		return false
	}
	for path != "/" {
		dir := filepath.Join(cgroups, path)
		maxBytes, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if err != nil {
			return false
		}
		if max := strings.TrimSpace(string(maxBytes)); max != "max" {
			limit, err := strconv.ParseUint(max, 10, 64)
			if err != nil {
				return false
			}
			cur, err := os.ReadFile(filepath.Join(dir, "memory.current"))
			if err != nil {
				return false
			}
			used, err := strconv.ParseUint(strings.TrimSpace(string(cur)), 10, 64)
			if err != nil || used >= limit || limit-used < minimumFree {
				return false
			}
		}
		path = filepath.Dir(path)
	}
	return true
}
