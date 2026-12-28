// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"os"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

var errPriorLoad = errors.New("Previous load possible, restart the application to recover")

// prepareHistory creates the marker directory and removes the markers of exited
// JVMs. java.plugin accepts exports only from marked JVMs, so a directory that it
// cannot read rules out a load.
func prepareHistory(procRoot, dir string) error {
	if err := os.Mkdir(dir, 0755); err != nil && !os.IsExist(err) || checkTrusted(dir) != nil {
		return errors.New("Cannot verify same-boot load history" + tryAgain)
	}
	const readable = 0005
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode()&readable != readable {
		return errors.New("The Netdata account cannot read the load history in " + dir +
			". Give this directory the mode 0755, then restart the job.")
	}
	if marker.RemoveExited(procRoot, dir) != nil {
		return errors.New("Cannot verify same-boot load history" + tryAgain)
	}
	return nil
}

// checkUnloaded refuses a JVM that has or may have the agent.
func checkUnloaded(procRoot, dir string, id procfs.ID) error {
	marked, err := marker.Exists(dir, id)
	if err != nil || marked || jvm.ReadAgent(procRoot, id.PID).Running {
		return errPriorLoad
	}
	return nil
}
