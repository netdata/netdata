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

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
	"golang.org/x/sys/unix"
)

func runWorker(input io.Reader) error {
	if err := workerPrivileges(); err != nil {
		return err
	}
	var req protocol.AttachRequest
	if decode(bufio.NewReaderSize(input, maxRequest), &req) != nil || validateRequest(req) != nil ||
		req.UID != uint32(os.Getuid()) || req.GID != uint32(os.Getgid()) || current(req) != nil {
		return errors.New("worker request refused")
	}
	for _, name := range []string{javaAgentJar, javaAgentExtension} {
		if !visible(req.PID, filepath.Join(bundle(), name)) {
			return errors.New("instrumentation unavailable in target filesystem")
		}
	}
	template, err := os.ReadFile(filepath.Join(bundle(), javaAgentConfig))
	if err != nil {
		return err
	}
	cert, err := privateFile(req.Certificate)
	if err != nil {
		return err
	}
	config, err := privateFile(properties(req, string(template), cert))
	if err != nil || !visible(req.PID, config) || !visible(req.PID, cert) {
		return errors.New("private configuration unavailable in target filesystem")
	}
	java := filepath.Join(bundle(), "runtime/bin/java")
	args := []string{java, "-Xms16m", "-Xmx64m", "-XX:-UsePerfData", "-XX:+DisableAttachMechanism", "--add-modules=jdk.attach",
		"-cp", filepath.Join(bundle(), "attach"), "NetdataAttach",
		strconv.Itoa(req.PID), filepath.Join(bundle(), javaAgentJar), config}
	// Only the two one-word grants remain on stdin. The target's JVM reads
	// credentials from the sealed files, never argv or the environment.
	return execWorker(java, args)
}

func workerPrivileges() error {
	if os.Getuid() == 0 || os.Getuid() != os.Geteuid() || os.Getgid() != os.Getegid() {
		return errors.New("worker credentials are not dropped")
	}
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return err
	}
	if _, _, err = credentials(string(status)); err != nil {
		return err
	}
	for _, line := range strings.Split(string(status), "\n") {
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

func visible(pid int, path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	installed, err := file.Stat()
	if err != nil || !installed.Mode().IsRegular() {
		return false
	}
	target, err := os.Stat(filepath.Join(procfs.Root, strconv.Itoa(pid), "root", path))
	return err == nil && os.SameFile(installed, target)
}

func execWorker(path string, args []string) error {
	// Linux tracks the parent-death signal per thread. Go may exec the JVM
	// on a different thread from the one created by the supervisor.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0); err != nil {
		return err
	}
	return syscall.Exec(path, args, []string{"LANG=C", "LC_ALL=C"})
}
