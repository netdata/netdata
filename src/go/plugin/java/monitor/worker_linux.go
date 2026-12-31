// SPDX-License-Identifier: GPL-3.0-or-later

package monitor

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/marker"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

const cgroupfsRoot = "/sys/fs/cgroup"

// Environment of the workers and of the Java client that replaces them.
var workerEnv = []string{"LANG=C", "LC_ALL=C"}

// superviseWorker runs the helper again with the identity of the application and
// passes it the request. exchange talks to it. The error tells how the worker ended.
func superviseWorker(
	ctx context.Context,
	operation string,
	req protocol.Request,
	exchange func(input io.Writer, output io.Reader),
) error {
	worker := exec.Command("/proc/self/exe", operation)
	worker.Env = workerEnv
	worker.Dir = "/"
	credentials := &syscall.Credential{Uid: req.UID, Gid: req.GID, Groups: []uint32{}}
	input, err := worker.StdinPipe()
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := worker.StdoutPipe()
	if err != nil {
		return err
	}
	defer output.Close()

	// The restrictions apply to this OS thread only. Stay on it until it has
	// forked the worker, which passes them on to all its threads and the JVM.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := restrictThread(); err != nil {
		return err
	}
	return supervise(ctx, worker, credentials, func() {
		defer input.Close()
		if json.NewEncoder(input).Encode(req) == nil {
			exchange(input, output)
		}
	})
}

func restrictThread() error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var capabilities [2]unix.CapUserData
	if err := unix.Capget(&header, &capabilities[0]); err != nil {
		return errors.New("cannot inspect the capabilities of the helper")
	}
	capabilities[0].Inheritable, capabilities[1].Inheritable = 0, 0
	if unix.Capset(&header, &capabilities[0]) != nil || unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0) != nil {
		return errors.New("cannot restrict the privileges of the helper")
	}
	return nil
}

func runAttachWorker(input io.Reader, output io.Writer) error {
	req, err := readWorkerRequest(input, checkAttachable)
	if err != nil {
		return err
	}
	if reason := hiddenFromLoad(procfs.Root, req.PID); reason != "" {
		return refuse(output, reason)
	}
	// Only the two one-word grants remain on stdin.
	return runClient("attach", strconv.Itoa(req.PID), bundlePath(agentJar), bundlePath(agentProperties))
}

func runCheckWorker(input io.Reader, output io.Writer) error {
	req, err := readWorkerRequest(input, checkRequested)
	if err != nil {
		return err
	}
	if req.Running {
		if reason := hiddenFromLoad(procfs.Root, req.PID); reason != "" {
			return refuse(output, reason)
		}
		return runClient(askLoad, strconv.Itoa(req.PID), bundlePath(launcherJar))
	}
	if reason := hiddenFrom(procfs.Root, req.PID); reason != "" {
		return refuse(output, reason)
	}
	return runClient(startQuestion(marker.Dir, req.ID()), strconv.Itoa(req.PID), bundlePath(launcherJar))
}

// Questions for the Java client about a process, see NetdataAttach.java.
const (
	askStart   = "START"
	askRestart = "RESTART"
	askLoad    = "LOAD"
)

// startQuestion tells the client whether the agent in the process can be the one of
// Netdata. Only root can create a marker, so an application cannot claim it.
func startQuestion(markerDir string, id procfs.ID) string {
	if marked, err := marker.Exists(markerDir, id); err == nil && marked {
		return askRestart
	}
	return askStart
}

// hiddenFromLoad looks for what a load into the running JVM needs. The Java client reads
// the memory limits itself then, so the target need not see them.
func hiddenFromLoad(procRoot string, pid int) string {
	if !sees(procRoot, pid, agentJar, agentExtension, agentProperties) {
		return protocol.RefusedHidden
	}
	if _, unified := cgroupPath(procRoot, pid); !unified {
		return protocol.RefusedCgroups
	}
	return ""
}

// hiddenFrom looks for everything that systemd, the JVM and the launcher read because
// of the launch option. It returns the reason if the target cannot read all of it.
func hiddenFrom(procRoot string, pid int) string {
	group, unified := cgroupPath(procRoot, pid)
	switch {
	case !sees(procRoot, pid, startFile, launcherJar, agentJar, agentExtension, agentProperties):
		return protocol.RefusedHidden
	case !unified:
		return protocol.RefusedCgroups
	case !targetOpens(procRoot, pid, filepath.Join(procfs.Root, "meminfo")):
		return protocol.RefusedMeminfo
	case !seesLimits(procRoot, pid, group):
		return protocol.RefusedLimits
	default:
		return ""
	}
}

// refuse gives the answer in place of the Java client.
func refuse(output io.Writer, reason string) error {
	_, err := fmt.Fprintln(output, strings.ToUpper(reason))
	return err
}

// runClient replaces the worker with the Java client.
func runClient(arguments ...string) error {
	java := jvm.BundledJava()
	return execSupervised(java, append([]string{
		java, "-Xms16m", "-Xmx64m", "-XX:-UsePerfData", "-XX:+DisableAttachMechanism", "--add-modules=jdk.attach",
		"--add-exports=jdk.attach/sun.tools.attach=ALL-UNNAMED", "-cp", bundlePath(attachClientDir), attachClientClass,
	}, arguments...))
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

// readWorkerRequest also confirms that the worker has the identity of the application.
func readWorkerRequest(
	input io.Reader,
	checkTarget func(procRoot string, req protocol.Request) error,
) (protocol.Request, error) {
	if err := checkPrivilegesDropped(); err != nil {
		return protocol.Request{}, err
	}
	req, err := readRequest(bufio.NewReaderSize(input, maxRequest))
	if err != nil || validateRequest(req) != nil ||
		req.UID != uint32(os.Getuid()) || req.GID != uint32(os.Getgid()) || checkTarget(procfs.Root, req) != nil {
		return protocol.Request{}, errors.New("worker request refused")
	}
	return req, nil
}

// sees reports whether the target can read these files of the bundle.
func sees(procRoot string, pid int, files ...string) bool {
	return !slices.ContainsFunc(files, func(name string) bool { return !visible(procRoot, pid, bundlePath(name)) })
}

// cgroupPath returns the cgroup v2 path of a process. Supported hosts have no other hierarchy.
func cgroupPath(procRoot string, pid int) (string, bool) {
	data, err := os.ReadFile(procfs.Path(procRoot, pid, "cgroup"))
	if err != nil {
		return "", false
	}
	path, ok := strings.CutPrefix(strings.TrimSuffix(string(data), "\n"), "0::")
	if !ok || !filepath.IsAbs(path) || strings.Contains(path, "\n") || filepath.Clean(path) != path {
		return "", false
	}
	return path, true
}

// seesLimits reports whether the launcher can read the limits of its service. A
// service with a cgroup namespace of its own cannot. A service without memory
// accounting has no limits, and only the other file.
func seesLimits(procRoot string, pid int, group string) bool {
	dir := filepath.Join(cgroupfsRoot, group)
	return group != "/" && (targetOpens(procRoot, pid, filepath.Join(dir, "memory.max")) ||
		targetOpens(procRoot, pid, filepath.Join(dir, "cgroup.controllers")))
}

// targetOpens reports whether the target can read a file of the kernel. A service can
// have a procfs of its own, so it is not always the same file.
func targetOpens(procRoot string, pid int, path string) bool {
	file, err := os.Open(procfs.Path(procRoot, pid, filepath.Join("root", path)))
	if err != nil {
		return false
	}
	_ = file.Close()
	return true
}

// visible reports whether the target opens the same regular file at this path.
func visible(procRoot string, pid int, path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	own, err := file.Stat()
	if err != nil || !own.Mode().IsRegular() {
		return false
	}
	target, err := os.Stat(procfs.Path(procRoot, pid, filepath.Join("root", path)))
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
