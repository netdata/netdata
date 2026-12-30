// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Procfs appends this to the executable of a process whose file was unlinked.
const deletedSuffix = " (deleted)"

// checkTarget refuses a JVM that cannot have the agent, however it is loaded.
func checkTarget(procRoot string, req protocol.Request) error {
	_, err := inspectTarget(procRoot, req)
	return err
}

// checkAttachable also refuses a JVM that forbids a load while it runs.
func checkAttachable(procRoot string, req protocol.Request) error {
	p, err := inspectTarget(procRoot, req)
	if err == nil && p.AttachDisabled {
		err = errors.New("JVM launch disallows attachment or agent loading")
	}
	return err
}

// checkRequested makes the checks for the way that the request asks about.
func checkRequested(procRoot string, req protocol.Request) error {
	if req.Running {
		return checkAttachable(procRoot, req)
	}
	return checkLaunchable(procRoot, req)
}

// checkLaunchable also refuses a JVM that might not start with the launch option,
// although the account of the application can read the bundle.
func checkLaunchable(procRoot string, req protocol.Request) error {
	readable := labelAllowsBundle(procRoot, req.PID)
	// This also confirms that the answer is about the target.
	if err := checkTarget(procRoot, req); err != nil {
		return err
	}
	if !readable {
		return errors.New(protocol.RefusalDetail(protocol.RefusedConfined))
	}
	return nil
}

// labelAllowsBundle reports whether no security module can keep the JVM from reading
// the bundle. Another profile can allow that, too, but procfs has only its name.
func labelAllowsBundle(procRoot string, pid int) bool {
	label, err := readLabel(procfs.Path(procRoot, pid, "attr/current"))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.EINVAL) {
		// The kernel has no such module.
		return true
	}
	if err != nil {
		return false
	}
	if label == "" {
		return false
	}
	// With the same label, the worker proves the access when it reads the bundle. In a
	// container, one profile can apply to every process.
	if own, err := readLabel(filepath.Join(procRoot, "self/attr/current")); err == nil && own == label {
		return true
	}
	// AppArmor has the mode of a profile in parentheses.
	if label == "unconfined" || strings.HasSuffix(label, " (unconfined)") || strings.HasSuffix(label, " (complain)") {
		return true
	}
	// SELinux has user:role:type:level. A service without a policy of its own has the
	// type unconfined_service_t.
	fields := strings.Split(label, ":")
	return len(fields) > 3 && strings.HasPrefix(fields[2], "unconfined_")
}

// readLabel returns what a security module calls the confinement of a process.
func readLabel(path string) (string, error) {
	data, err := os.ReadFile(path)
	return strings.TrimRight(string(data), "\x00\n"), err
}

// inspectTarget repeats the checks of java.plugin and adds those that need the
// privileges of root or of the application user.
func inspectTarget(procRoot string, req protocol.Request) (*jvm.Process, error) {
	if err := checkExecutable(procRoot, req.PID); err != nil {
		return nil, err
	}
	if err := checkIsolation(procRoot, req.PID); err != nil {
		return nil, err
	}
	// Inspect last. It confirms that the process has not been replaced meanwhile.
	p, err := jvm.Inspect(procRoot, req.PID)
	if err != nil || p == nil || p.ID != req.ID() ||
		p.UID != req.UID || p.GID != req.GID || p.JAR != req.JAR {
		return nil, errors.New("Process identity changed" + tryAgain)
	}
	if !p.Eligible {
		return nil, errors.New(p.Reason)
	}
	return p, nil
}

func checkExecutable(procRoot string, pid int) error {
	exe, err := os.Readlink(procfs.Path(procRoot, pid, "exe"))
	if err != nil {
		return errors.New("Cannot inspect Java executable" + tryAgain)
	}
	path, deleted := strings.CutSuffix(exe, deletedSuffix)
	switch {
	case filepath.Base(path) != "java", path == jvm.BundledJava():
		return errors.New("Unsupported Java executable. Start the application with the java command.")
	case deleted:
		return errors.New("Java executable has been replaced. Restart the application.")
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
			return errors.New("Cannot inspect host " + name + tryAgain)
		}
		target, err := os.Stat(filepath.Join(procRoot, strconv.Itoa(pid), entry))
		if err != nil {
			return errors.New("Cannot inspect process " + name + tryAgain)
		}
		if !os.SameFile(host, target) {
			return errors.New("Different " + name + " is unsupported. Run the application without this isolation.")
		}
	}
	return nil
}
