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
	"strconv"
	"strings"
	"syscall"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/jvm"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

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
	return runWorker(input, output, checkAttachable, []string{agentJar, agentExtension, agentProperties},
		func(pid string) []string {
			// Only the two one-word grants remain on stdin.
			return []string{"attach", pid, bundlePath(agentJar), bundlePath(agentProperties)}
		})
}

// runCheckWorker looks for everything that the JVM and systemd read because of the
// launch option.
func runCheckWorker(input io.Reader, output io.Writer) error {
	return runWorker(input, output, checkTarget,
		[]string{startFile, launcherJar, agentJar, agentExtension, agentProperties},
		func(pid string) []string { return []string{"examine", pid, bundlePath(launcherJar)} })
}

// runWorker checks as the application user that the JVM can read the files of the
// bundle, then replaces itself with the Java client.
func runWorker(
	input io.Reader,
	output io.Writer,
	checkTarget func(procRoot string, req protocol.Request) error,
	files []string,
	arguments func(pid string) []string,
) error {
	if err := checkPrivilegesDropped(); err != nil {
		return err
	}
	req, err := readWorkerRequest(input, checkTarget)
	if err != nil {
		return err
	}
	for _, name := range files {
		if !visible(req.PID, bundlePath(name)) {
			_, err := fmt.Fprintln(output, strings.ToUpper(protocol.RefusedHidden))
			return err
		}
	}
	java := jvm.BundledJava()
	return execSupervised(java, append([]string{
		java, "-Xms16m", "-Xmx64m", "-XX:-UsePerfData", "-XX:+DisableAttachMechanism", "--add-modules=jdk.attach",
		"-cp", bundlePath(attachClientDir), attachClientClass,
	}, arguments(strconv.Itoa(req.PID))...))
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

func readWorkerRequest(
	input io.Reader,
	checkTarget func(procRoot string, req protocol.Request) error,
) (protocol.Request, error) {
	req, err := readRequest(bufio.NewReaderSize(input, maxRequest))
	if err != nil || validateRequest(req) != nil ||
		req.UID != uint32(os.Getuid()) || req.GID != uint32(os.Getgid()) || checkTarget(procfs.Root, req) != nil {
		return protocol.Request{}, errors.New("worker request refused")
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
