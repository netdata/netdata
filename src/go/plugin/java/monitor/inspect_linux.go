// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Procfs appends this to the executable of a process whose file was unlinked.
const deletedSuffix = " (deleted)"

// Over-limit command lines are refused. A prefix is not the complete launch.
const maxCmdline = 64 << 10

const (
	// The launcher needs time to open the application JAR before the only load attempt.
	// Age does not imply that the application is idle.
	startupSeconds = 10
	// Linux x86-64 reports start times in USER_HZ.
	ticksPerSecond = 100
)

// inspect describes one JVM and whether it can be loaded. It returns nil for
// processes other than application JVMs.
func inspect(procRoot string, pid int, boot string) (*protocol.Process, error) {
	dir := filepath.Join(procRoot, strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(dir, "exe"))
	if err != nil {
		return nil, err
	}
	// The bundled Java runs only the Attach client.
	if filepath.Base(strings.TrimSuffix(exe, deletedSuffix)) != "java" || exe == bundlePath(bundledJava) {
		return nil, nil
	}
	start, err := procfs.StartTime(procRoot, pid)
	if err != nil {
		return nil, err
	}
	status, err := os.ReadFile(filepath.Join(dir, "status"))
	if err != nil {
		return nil, err
	}
	uid, gid, credentialsErr := parseCredentials(string(status))
	if credentialsErr != nil && !errors.Is(credentialsErr, errMixedCredentials) {
		return nil, credentialsErr
	}
	cmdline, err := readBounded(filepath.Join(dir, "cmdline"), maxCmdline)
	if err != nil && !errors.Is(err, errTooLarge) {
		return nil, err
	}
	application, launchRefusal := parseLaunch(cmdline)

	p := &protocol.Process{
		PID:         pid,
		StartTime:   start,
		BootID:      boot,
		UID:         uid,
		GID:         gid,
		Application: application,
		Location:    "Native host",
	}
	if refusal := isolationRefusal(procRoot, dir); refusal != "" {
		p.Location, p.Reason = "Unsupported namespace/root filesystem", refusal
		return p, nil
	}
	switch {
	case credentialsErr != nil:
		p.Reason = "Mixed process credentials are unsupported"
	case uid == 0:
		p.Reason = "Root-owned JVMs are unsupported"
	case gid == 0:
		p.Reason = "Root group JVMs are unsupported"
	case strings.HasSuffix(exe, deletedSuffix):
		p.Reason = "Java executable has been replaced"
	case launchRefusal != "":
		p.Reason = launchRefusal
	case !startupComplete(procRoot, start):
		p.Reason = "Waiting for JVM startup"
	default:
		p.Eligible = true
	}
	return p, nil
}

// isolationRefusal explains why a process does not share the host environment.
// A separate mount namespace alone is accepted, because systemd PrivateTmp creates one.
func isolationRefusal(procRoot, dir string) string {
	self := filepath.Join(procRoot, "self")
	for _, ns := range []string{"pid", "user", "net"} {
		host, err := os.Stat(filepath.Join(self, "ns", ns))
		if err != nil {
			return "Cannot inspect host namespaces"
		}
		target, err := os.Stat(filepath.Join(dir, "ns", ns))
		if err != nil {
			return "Cannot inspect process namespaces"
		}
		if !os.SameFile(host, target) {
			return "Different " + ns + " namespace is unsupported"
		}
	}
	host, err := os.Stat(filepath.Join(self, "root"))
	if err != nil {
		return "Cannot inspect host root filesystem"
	}
	target, err := os.Stat(filepath.Join(dir, "root"))
	if err != nil {
		return "Cannot inspect process root filesystem"
	}
	if !os.SameFile(host, target) {
		return "Different root filesystem is unsupported"
	}
	return ""
}

func startupComplete(procRoot string, start uint64) bool {
	data, err := os.ReadFile(filepath.Join(procRoot, "uptime"))
	if err != nil {
		return false
	}
	uptime, _, _ := strings.Cut(string(data), " ")
	seconds, err := strconv.ParseFloat(uptime, 64)
	return err == nil && seconds >= float64(start)/ticksPerSecond+startupSeconds
}

var errTooLarge = errors.New("file exceeds the read limit")

// readBounded returns errTooLarge without data when the file exceeds the limit.
func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, errTooLarge
	}
	return data, err
}
