// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Procfs appends this to the executable of a process whose file was unlinked.
const deletedSuffix = " (deleted)"

// checkTarget repeats the checks of java.plugin and adds those that need the
// privileges of root or of the application user.
func checkTarget(procRoot string, req protocol.AttachRequest) error {
	if err := checkExecutable(procRoot, req.PID); err != nil {
		return err
	}
	if err := checkIsolation(procRoot, req.PID); err != nil {
		return err
	}
	// Inspect last. It confirms that the process has not been replaced meanwhile.
	p, err := jvm.Inspect(procRoot, req.PID)
	if err != nil || p == nil || p.ID != req.ID() ||
		p.UID != req.UID || p.GID != req.GID || p.JAR != req.JAR {
		return errors.New("Process identity changed")
	}
	if !p.Eligible {
		return errors.New(p.Reason)
	}
	if p.AttachDisabled {
		return errors.New("JVM launch disallows attachment or agent loading")
	}
	return nil
}

func checkExecutable(procRoot string, pid int) error {
	exe, err := os.Readlink(procfs.Path(procRoot, pid, "exe"))
	if err != nil {
		return errors.New("Cannot inspect Java executable")
	}
	path, deleted := strings.CutSuffix(exe, deletedSuffix)
	switch {
	case filepath.Base(path) != "java", path == jvm.BundledJava():
		return errors.New("Unsupported Java executable")
	case deleted:
		return errors.New("Java executable has been replaced")
	}
	return nil
}

// checkIsolation requires that the process shares the host environment. A
// separate mount namespace alone is accepted, because systemd PrivateTmp creates one.
func checkIsolation(procRoot string, pid int) error {
	for name, entry := range map[string]string{
		"pid namespace":   "ns/pid",
		"user namespace":  "ns/user",
		"net namespace":   "ns/net",
		"root filesystem": "root",
	} {
		host, err := os.Stat(filepath.Join(procRoot, "self", entry))
		if err != nil {
			return errors.New("Cannot inspect host " + name)
		}
		target, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(pid), entry))
		if err != nil {
			return errors.New("Cannot inspect process " + name)
		}
		if !os.SameFile(host, target) {
			return errors.New("Different " + name + " is unsupported")
		}
	}
	return nil
}
