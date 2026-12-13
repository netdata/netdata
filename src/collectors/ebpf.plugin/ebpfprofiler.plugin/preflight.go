// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux && (amd64 || arm64)

package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Capability numbers of linux/capability.h.
const (
	capSysAdmin = 21
	capPerfmon  = 38
	capBPF      = 39
)

// preflight reports why this process cannot profile the host, in words an
// operator can act on. The engine fails in the same situations, but with the
// error of whichever system call it tried first. A container that was not
// given the access the profiler needs stops here.
//
// procRoot is the mount point of procfs and euid the effective user ID.
func preflight(procRoot string, euid int) error {
	if euid != 0 {
		return errors.New("not running as root: the plugin file must be owned by root with the setuid bit (mode 4750)")
	}
	if !inHostPIDNamespace(procRoot) {
		return errors.New("not in the PID namespace of the host: in a container, share it (docker run --pid=host)")
	}
	caps, err := effectiveCapabilities(procRoot)
	if err != nil {
		return err
	}
	if !hasCapability(caps, capSysAdmin) && !(hasCapability(caps, capBPF) && hasCapability(caps, capPerfmon)) {
		return errors.New("CAP_SYS_ADMIN is missing, which loading eBPF programs needs: " +
			"in a container, add it (docker run --cap-add SYS_ADMIN) or run the container privileged")
	}
	hidden, err := kernelAddressesHidden(procRoot)
	if err != nil {
		return err
	}
	if hidden {
		return errors.New("the kernel hides its symbol addresses from this process: CAP_SYSLOG is missing " +
			"(under systemd, the drop-in netdata.service.d/ebpf-profiler.conf adds it; " +
			"in a container, docker run --cap-add SYSLOG), or kernel.kptr_restrict is 2")
	}
	return nil
}

// inHostPIDNamespace reports whether process 2 is kthreadd, the parent of the
// kernel threads, which exists only in the initial PID namespace.
func inHostPIDNamespace(procRoot string) bool {
	comm, err := os.ReadFile(filepath.Join(procRoot, "2", "comm"))
	if err != nil || strings.TrimSpace(string(comm)) != "kthreadd" {
		return false
	}
	// A kernel thread has no command line.
	cmdline, err := os.ReadFile(filepath.Join(procRoot, "2", "cmdline"))
	return err == nil && len(cmdline) == 0
}

// effectiveCapabilities returns the effective capability set of this process.
func effectiveCapabilities(procRoot string) (uint64, error) {
	path := filepath.Join(procRoot, "self", "status")
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if value, ok := strings.CutPrefix(sc.Text(), "CapEff:"); ok {
			caps, err := strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			if err != nil {
				return 0, fmt.Errorf("%s: CapEff: %w", path, err)
			}
			return caps, nil
		}
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("%s: %w", path, err)
	}
	return 0, fmt.Errorf("%s: no CapEff line", path)
}

func hasCapability(caps uint64, capability uint) bool {
	return caps&(1<<capability) != 0
}

// kernelAddressesHidden reports whether kallsyms shows every address as zero,
// which is how the kernel answers a process that may not see them
// (kernel.kptr_restrict). Per-CPU symbols at the start of the file can be at
// address zero for real, so a bounded number of lines is read.
func kernelAddressesHidden(procRoot string) (bool, error) {
	const maxLines = 4096
	path := filepath.Join(procRoot, "kallsyms")
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for lines := 0; lines < maxLines && sc.Scan(); lines++ {
		address, _, _ := strings.Cut(sc.Text(), " ")
		if strings.Trim(address, "0") != "" {
			return false, nil
		}
	}
	if err := sc.Err(); err != nil {
		return false, fmt.Errorf("%s: %w", path, err)
	}
	return true, nil
}
