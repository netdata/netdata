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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// A load marker is an empty file named after the process that may have loaded
// the agent. The directory lasts until reboot, outside both varlib and the
// Agent's RuntimeDirectory, because a reinstall or a second installation must
// never repeat an uncertain load.
const markersDir = "/run/netdata-java"

func markerName(pid int, start uint64) string {
	return fmt.Sprintf("%d-%d", pid, start)
}

func parseMarkerName(name string) (pid int, start uint64, ok bool) {
	pidText, startText, _ := strings.Cut(name, "-")
	pid, pidErr := strconv.Atoi(pidText)
	start, startErr := strconv.ParseUint(startText, 10, 64)
	if pidErr != nil || startErr != nil || pid <= 0 || start == 0 || markerName(pid, start) != name {
		return 0, 0, false
	}
	return pid, start, true
}

func checkUnmarked(req protocol.AttachRequest) error {
	if err := os.Mkdir(markersDir, 0700); err != nil && !os.IsExist(err) || checkTrusted(markersDir) != nil {
		return errors.New("Cannot verify same-boot load history")
	}
	if _, err := os.Lstat(filepath.Join(markersDir, markerName(req.PID, req.StartTime))); !os.IsNotExist(err) {
		return errors.New("Previous load possible, restart the application to recover")
	}
	return nil
}

// reserveLoad creates the marker before the final admission check. An
// interruption after that point can only prevent a load, never repeat one. A
// refusal removes the marker, because the worker was not told to load the agent.
func reserveLoad(dir string, pid int, start uint64, admit func() error) error {
	if err := createMarker(dir, pid, start); err != nil {
		return err
	}
	if err := admit(); err != nil {
		_ = os.Remove(filepath.Join(dir, markerName(pid, start)))
		return err
	}
	return nil
}

func createMarker(dir string, pid int, start uint64) error {
	f, err := os.OpenFile(filepath.Join(dir, markerName(pid, start)), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil || f.Close() != nil {
		return errors.New("Unable to reserve this JVM for loading")
	}
	return nil
}

// liveMarkers returns the marked processes by PID and removes the markers of
// exited ones. It includes markers whose JVM cannot be inspected, so they still
// consume a slot.
func liveMarkers(ctx context.Context, procRoot, dir, boot string) (map[int]protocol.Process, error) {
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
		pid, start, ok := parseMarkerName(entry.Name())
		if !ok {
			continue
		}
		if processExited(procRoot, pid, start) {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
			continue
		}
		if _, duplicate := live[pid]; duplicate || len(live) >= protocol.MaxProcesses {
			return nil, errors.New("ambiguous or oversized Java load history")
		}
		live[pid] = protocol.Process{PID: pid, StartTime: start, BootID: boot, PriorLoad: true}
	}
	return live, nil
}

// processExited requires proof. An unreadable or partial procfs entry is not evidence of exit.
func processExited(procRoot string, pid int, start uint64) bool {
	current, err := procfs.StartTime(procRoot, pid)
	if err != nil {
		return errors.Is(err, os.ErrNotExist) || errors.Is(err, procfs.ErrExited)
	}
	return current != start
}
