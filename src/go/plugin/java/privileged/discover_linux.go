// SPDX-License-Identifier: GPL-3.0-or-later

package privileged

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
)

const procRoot = "/proc"

// Avoid retaining all launcher arguments per JVM. Reject over-limit
// command lines instead of treating a prefix as the complete launch.
const maxCommand = 64 << 10

// The collector accepts a 1 MiB discovery response. Each fixed-format
// process record, including the 128-byte display name, fits within 512 bytes.
const maxProcesses = protocol.MaxProcesses

var errTooLarge = errors.New("process input too large")

func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(b)) > limit {
		return nil, errTooLarge
	}
	return b, err
}

func bootID(root string) (string, error) {
	b, err := os.ReadFile(filepath.Join(root, "sys/kernel/random/boot_id"))
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(b))
	if len(id) != 36 {
		return "", fmt.Errorf("invalid boot identity")
	}
	return id, nil
}

func namespaceReason(root, proc string) string {
	for _, ns := range []string{"pid", "user", "net"} {
		own, err := os.Stat(filepath.Join(root, "self/ns", ns))
		if err != nil {
			return "Cannot inspect host namespaces"
		}
		target, err := os.Stat(filepath.Join(proc, "ns", ns))
		if err != nil {
			return "Cannot inspect process namespaces"
		}
		if !os.SameFile(own, target) {
			return "Different " + ns + " namespace is unsupported"
		}
	}
	own, err := os.Stat(filepath.Join(root, "self/root"))
	if err != nil {
		return "Cannot inspect host root filesystem"
	}
	target, err := os.Stat(filepath.Join(proc, "root"))
	if err != nil {
		return "Cannot inspect process root filesystem"
	}
	if !os.SameFile(own, target) {
		return "Different root filesystem is unsupported"
	}
	return ""
}

func inspect(root string, pid int, boot string) (*protocol.Process, error) {
	proc := filepath.Join(root, strconv.Itoa(pid))
	exe, err := os.Readlink(filepath.Join(proc, "exe"))
	if err != nil {
		return nil, err
	}
	if filepath.Base(strings.TrimSuffix(exe, " (deleted)")) != "java" || exe == filepath.Join(bundle(), "runtime/bin/java") {
		return nil, nil
	}
	stat, err := os.ReadFile(filepath.Join(proc, "stat"))
	if err != nil {
		return nil, err
	}
	start, err := startTime(string(stat))
	if err != nil {
		return nil, err
	}
	status, err := os.ReadFile(filepath.Join(proc, "status"))
	if err != nil {
		return nil, err
	}
	uid, gid, credentialErr := credentials(string(status))
	if credentialErr != nil && !errors.Is(credentialErr, errMixedCredentials) {
		return nil, credentialErr
	}
	cmd, err := readBounded(filepath.Join(proc, "cmdline"), maxCommand)
	if err != nil && !errors.Is(err, errTooLarge) {
		return nil, err
	}
	name, reason := application(cmd)
	p := &protocol.Process{
		PID:         pid,
		StartTime:   start,
		BootID:      boot,
		UID:         uid,
		GID:         gid,
		Application: name,
		Location:    "Native host",
	}
	p.Reason = namespaceReason(root, proc)
	if p.Reason != "" {
		p.Location = "Unsupported namespace/root filesystem"
	} else if credentialErr != nil {
		p.Reason = "Mixed process credentials are unsupported"
	} else if uid == 0 {
		p.Reason = "Root-owned JVMs are unsupported"
	} else if gid == 0 {
		p.Reason = "Root group JVMs are unsupported"
	} else if strings.HasSuffix(exe, " (deleted)") {
		p.Reason = "Java executable has been replaced"
	} else {
		p.Reason = reason
	}
	if p.Reason == "" && !startupComplete(root, start) {
		p.Reason = "Waiting for JVM startup"
	}
	p.Eligible = p.Reason == ""
	return p, nil
}

// Allow the launcher to open its application JAR before a one-shot attempt.
// Linux x86-64 reports starttime in USER_HZ (100 ticks per second).
// Age does not imply that the application is idle.
func startupComplete(root string, start uint64) bool {
	data, err := os.ReadFile(filepath.Join(root, "uptime"))
	if err != nil {
		return false
	}
	uptime, _, _ := strings.Cut(string(data), " ")
	seconds, err := strconv.ParseFloat(uptime, 64)
	return err == nil && seconds >= float64(start)/100+10
}

func discover(root, history string) (protocol.Discovery, error) {
	out := protocol.Discovery{Version: protocol.DiscoveryVersion, Processes: []protocol.Process{}}
	boot, err := bootID(root)
	if err != nil {
		return out, err
	}
	dir, err := os.Open(root)
	if err != nil {
		return out, err
	}
	defer dir.Close()
	// Stream procfs in batches: only Java rows count towards the response,
	// but unrelated processes can greatly outnumber those rows.
	deadline := time.Now().Add(helperDeadline)
	for {
		entries, err := dir.ReadDir(256)
		if err == io.EOF {
			break
		}
		if err != nil {
			return out, err
		}
		if time.Now().After(deadline) {
			return protocol.Discovery{}, errors.New("Java discovery timed out")
		}
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 {
				continue
			}
			p, err := inspect(root, pid, boot)
			if err != nil || p == nil {
				continue
			}
			if len(out.Processes) == maxProcesses {
				return protocol.Discovery{}, errors.New("Java discovery response exceeds process limit")
			}
			out.Processes = append(out.Processes, *p)
		}
	}
	markers, err := liveAttempts(root, history, boot)
	if err != nil {
		return protocol.Discovery{}, err
	}
	for i := range out.Processes {
		p := &out.Processes[i]
		if marker, ok := markers[p.PID]; ok && marker.StartTime == p.StartTime {
			p.PriorLoad = true
			delete(markers, p.PID)
		}
	}
	if len(out.Processes)+len(markers) > maxProcesses {
		return protocol.Discovery{}, errors.New("Java discovery response exceeds process limit")
	}
	for _, marker := range markers {
		out.Processes = append(out.Processes, marker)
	}
	sort.Slice(out.Processes, func(i, j int) bool { return out.Processes[i].PID < out.Processes[j].PID })
	return out, nil
}
