// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Keep a boot-local fence outside both varlib and the Agent's RuntimeDirectory.
// A reinstall or a second installation must never repeat an uncertain load.
const attemptsDir = "/run/netdata-java"

func attemptName(req protocol.AttachRequest) string {
	return fmt.Sprintf("%d-%d", req.PID, req.StartTime)
}

func checkAttempt(req protocol.AttachRequest) error {
	if err := os.Mkdir(attemptsDir, 0700); err != nil && !os.IsExist(err) || trusted(attemptsDir) != nil {
		return errors.New("Cannot verify same-boot load history")
	}
	if _, err := os.Lstat(filepath.Join(attemptsDir, attemptName(req))); !os.IsNotExist(err) {
		return errors.New("Previous load possible, restart the application to recover")
	}
	return nil
}

func recordAttempt(req protocol.AttachRequest) error {
	if err := checkAttempt(req); err != nil {
		return err
	}
	return reserve(attemptsDir, req)
}

func reserve(dir string, req protocol.AttachRequest) error {
	f, err := os.OpenFile(filepath.Join(dir, attemptName(req)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil || f.Close() != nil {
		return errors.New("Unable to reserve this JVM for loading")
	}
	return nil
}

// An unreadable or partial scan is not evidence of exit. Include even those
// markers whose JVM cannot be inspected, so they still consume a slot.
func liveAttempts(ctx context.Context, proc, dir, boot string) (map[int]protocol.Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	live := make(map[int]protocol.Process)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		pid, ticks, ok := strings.Cut(entry.Name(), "-")
		id, err := strconv.Atoi(pid)
		if !ok || err != nil || id <= 0 || strconv.Itoa(id) != pid {
			continue
		}
		want, err := strconv.ParseUint(ticks, 10, 64)
		if err != nil || want == 0 || strconv.FormatUint(want, 10) != ticks {
			continue
		}
		stat, readErr := os.ReadFile(filepath.Join(proc, pid, "stat"))
		got, parseErr := startTime(string(stat))
		if os.IsNotExist(readErr) || readErr == nil && (errors.Is(parseErr, errExited) || parseErr == nil && got != want) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
			continue
		}
		if _, duplicate := live[id]; duplicate || len(live) >= maxProcesses {
			return nil, errors.New("ambiguous or oversized Java load history")
		}
		live[id] = protocol.Process{PID: id, StartTime: want, BootID: boot, PriorLoad: true}
	}
	return live, nil
}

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
