// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

// runWorker checks as the application user that the JVM can read the bundle, then
// replaces itself with the Attach client.
func runWorker(input io.Reader) error {
	if err := checkPrivilegesDropped(); err != nil {
		return err
	}
	req, err := readWorkerRequest(input)
	if err != nil {
		return err
	}
	for _, name := range []string{agentJar, agentExtension, agentProperties} {
		if !visible(req.PID, bundlePath(name)) {
			return errors.New("instrumentation unavailable in target filesystem")
		}
	}
	java := jvm.BundledJava()
	// Only the two one-word grants remain on stdin.
	return execSupervised(java, []string{
		java, "-Xms16m", "-Xmx64m", "-XX:-UsePerfData", "-XX:+DisableAttachMechanism", "--add-modules=jdk.attach",
		"-cp", bundlePath(attachClientDir), attachClientClass,
		strconv.Itoa(req.PID), bundlePath(agentJar), bundlePath(agentProperties),
	})
}

func checkPrivilegesDropped() error {
	if os.Getuid() == 0 || os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return errors.New("worker credentials are not dropped")
	}
	status, err := procfs.ReadStatus("/proc/self")
	if err != nil {
		return err
	}
	if status.Mixed {
		return errors.New("worker credentials are mixed")
	}
	data, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch f[0] {
		case "Groups:":
			if len(f) != 1 {
				return errors.New("worker supplementary groups remain")
			}
		case "CapInh:", "CapPrm:", "CapEff:", "CapAmb:":
			if len(f) != 2 || strings.Trim(f[1], "0") != "" {
				return errors.New("worker capabilities remain")
			}
		case "NoNewPrivs:":
			if len(f) != 2 || f[1] != "1" {
				return errors.New("worker no_new_privs is unset")
			}
		}
	}
	return nil
}

func readWorkerRequest(input io.Reader) (protocol.AttachRequest, error) {
	req, err := readRequest(bufio.NewReaderSize(input, maxRequest))
	if err != nil || validateRequest(req) != nil ||
		req.UID != uint32(os.Getuid()) || req.GID != uint32(os.Getgid()) || checkTarget(procfs.Root, req) != nil {
		return protocol.AttachRequest{}, errors.New("worker request refused")
	}
	return req, nil
}

// visible reports whether the target opens the same regular file at this path.
func visible(pid int, path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	own, err := file.Stat()
	if err != nil || !own.Mode().IsRegular() {
		return false
	}
	target, err := os.Stat(procfs.Path(procfs.Root, pid, filepath.Join("root", path)))
	return err == nil && os.SameFile(own, target)
}

// execSupervised replaces the worker with a program that dies with the supervisor.
func execSupervised(path string, args []string) error {
	// Linux tracks the parent-death signal per thread. Go may exec the JVM
	// on a different thread from the one created by the supervisor.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0); err != nil {
		return err
	}
	return syscall.Exec(path, args, workerEnv)
}
