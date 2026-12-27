// SPDX-License-Identifier: GPL-3.0-or-later

// Package procfs reads the process identity that java.plugin and its helper
// must agree on.
//
// Any account can run a process named java. Read every entry whose size such a
// process influences with ReadBounded. The kernel itself limits stat, comm and
// uptime to less than a page.
package procfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// Root is where Linux mounts procfs. Tests use a directory of their own.
const Root = "/proc"

// ErrExited reports a process that has exited but still has a procfs entry.
var ErrExited = errors.New("process exited")

// ErrTooLarge reports a file that exceeds the limit of ReadBounded.
var ErrTooLarge = errors.New("file exceeds the read limit")

// ID identifies one process of this boot. A PID alone can be reused.
type ID struct {
	PID int
	// StartTime is the birth of the process in clock ticks since boot.
	StartTime uint64
}

func (id ID) String() string { return fmt.Sprintf("%d:%d", id.PID, id.StartTime) }

// ParseID accepts only what String returns for a valid ID.
func ParseID(s string) (ID, bool) {
	pid, start, _ := strings.Cut(s, ":")
	var id ID
	var pidErr, startErr error
	id.PID, pidErr = strconv.Atoi(pid)
	id.StartTime, startErr = strconv.ParseUint(start, 10, 64)
	if pidErr != nil || startErr != nil || id.PID <= 0 || id.StartTime == 0 || id.String() != s {
		return ID{}, false
	}
	return id, true
}

// Exited reports a confirmed exit or PID reuse. An unreadable or partial procfs
// entry is not evidence of exit.
func Exited(root string, id ID) bool {
	start, err := StartTime(root, id.PID)
	switch {
	case err == nil:
		return start != id.StartTime
	case errors.Is(err, os.ErrNotExist):
		return !mayExist(id.PID)
	default:
		return errors.Is(err, ErrExited)
	}
}

// mayExist checks existence without delivering a signal. With hidepid, a live
// process has no visible entry. Permission denial is consistent with a running
// process of another user.
func mayExist(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	defer process.Release()
	err = process.Signal(syscall.Signal(0))
	return !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH)
}

// StartTime returns the birth ticks that distinguish a process from another one
// reusing its PID. A missing entry retains os.ErrNotExist.
func StartTime(root string, pid int) (uint64, error) {
	stat, err := os.ReadFile(Path(root, pid, "stat"))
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

// Path names an entry of one process.
func Path(root string, pid int, entry string) string {
	return filepath.Join(root, strconv.Itoa(pid), entry)
}

// ReadBounded returns ErrTooLarge and the first limit bytes when the file is larger.
func ReadBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return data[:limit], ErrTooLarge
	}
	return data, err
}
