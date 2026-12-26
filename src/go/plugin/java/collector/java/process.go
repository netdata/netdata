// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"errors"
	"os"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// processGone reports a confirmed exit or PID reuse. A process missing from a
// scan is not enough, because the scan can be partial.
func processGone(procRoot string, p protocol.Process) bool {
	start, err := procfs.StartTime(procRoot, p.PID)
	switch {
	case err == nil:
		return start != p.StartTime
	case errors.Is(err, os.ErrNotExist):
		return !mayExist(p.PID)
	default:
		return errors.Is(err, procfs.ErrExited)
	}
}

// mayExist checks existence without delivering a signal. With hidepid, a live
// process can be invisible to the plugin account. Permission denial is
// consistent with a running application owned by another user.
func mayExist(pid int) bool {
	process, err := os.FindProcess(pid)
	if err != nil {
		return true
	}
	defer process.Release()
	err = process.Signal(syscall.Signal(0))
	return !errors.Is(err, os.ErrProcessDone) && !errors.Is(err, syscall.ESRCH)
}
