// SPDX-License-Identifier: GPL-3.0-or-later

// Package jvm describes the Java applications of this host. It needs no
// privileges. java.plugin lists the JVMs with it, and the helper repeats the
// same checks before a load.
package jvm

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
)

// AgentThread is the idle thread that the Netdata extension starts, so that any
// account can see the agent in a JVM.
const AgentThread = "netdata-agent"

// ReasonStarting is the only Reason that ends without a restart of the JVM.
const ReasonStarting = "Waiting for JVM startup"

const (
	// Unrelated processes can greatly outnumber JVMs, so procfs is read in batches.
	procfsBatch = 256
	// maxProcesses bounds the work and the size of one list.
	maxProcesses = 2048
	// Over-limit command lines are refused. A prefix is not the complete launch.
	maxCmdline = 64 << 10
)

const (
	// The launcher needs time to open the application JAR before the only load attempt.
	// Age does not imply that the application is idle.
	startupSeconds = 10
	// Linux x86-64 reports start times in USER_HZ.
	ticksPerSecond = 100
)

// ErrHidden reports a procfs that hides the processes of other accounts.
var ErrHidden = errors.New("the Netdata account cannot see other processes, /proc is mounted with hidepid")

// Process is one JVM.
type Process struct {
	procfs.ID
	UID uint32
	GID uint32
	// JAR is the file name of the application, or empty when it is not known.
	JAR         string
	Application Application
	// Eligible is unset with a Reason when the agent must not be loaded.
	Eligible bool
	Reason   string
}

// BundledJava is the runtime that runs only the Attach client.
func BundledJava() string { return filepath.Join(buildinfo.StockDataDir, "java/runtime/bin/java") }

// List describes every JVM. It skips processes that cannot be inspected, because
// they may have exited meanwhile.
func List(ctx context.Context, procRoot string) ([]Process, error) {
	if _, err := os.ReadFile(procfs.Path(procRoot, 1, "stat")); err != nil {
		return nil, ErrHidden
	}
	own, err := procfs.ReadStatus(filepath.Join(procRoot, "self"))
	if err != nil {
		return nil, err
	}
	dir, err := os.Open(procRoot)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	accounts := accountNames{procRoot: procRoot}
	var processes []Process
	for {
		entries, err := dir.ReadDir(procfsBatch)
		if err == io.EOF {
			return processes, nil
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 {
				continue
			}
			p, err := inspect(procRoot, pid, own.PIDNamespaces, &accounts)
			if err != nil || p == nil {
				continue
			}
			if len(processes) == maxProcesses {
				return nil, errors.New("more than 2048 Java processes")
			}
			processes = append(processes, *p)
		}
	}
}

// Inspect returns nil for processes other than application JVMs.
func Inspect(procRoot string, pid int) (*Process, error) {
	own, err := procfs.ReadStatus(filepath.Join(procRoot, "self"))
	if err != nil {
		return nil, err
	}
	return inspect(procRoot, pid, own.PIDNamespaces, &accountNames{procRoot: procRoot})
}

func inspect(procRoot string, pid, ownPIDNamespaces int, accounts *accountNames) (*Process, error) {
	comm, err := os.ReadFile(procfs.Path(procRoot, pid, "comm"))
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(string(comm)) != "java" {
		return nil, nil
	}
	cmdline, cmdlineErr := procfs.ReadBounded(procfs.Path(procRoot, pid, "cmdline"), maxCmdline)
	if cmdlineErr != nil && !errors.Is(cmdlineErr, procfs.ErrTooLarge) {
		return nil, cmdlineErr
	}
	program, _, _ := strings.Cut(string(cmdline), "\x00")
	if filepath.Base(program) != "java" || program == BundledJava() {
		return nil, nil
	}
	if cmdlineErr != nil {
		cmdline = nil
	}
	status, err := procfs.ReadStatus(procfs.Path(procRoot, pid, ""))
	if err != nil {
		return nil, err
	}
	jar, launchRefusal := parseLaunch(cmdline)
	application, err := identify(procRoot, pid, status.UID, jar, accounts)
	if err != nil {
		return nil, err
	}
	// Read last. A caller that already knows this start time can then rely on
	// everything above belonging to the same process.
	start, err := procfs.StartTime(procRoot, pid)
	if err != nil {
		return nil, err
	}

	p := &Process{
		ID: procfs.ID{
			PID:       pid,
			StartTime: start,
		},
		UID:         status.UID,
		GID:         status.GID,
		JAR:         jar,
		Application: application,
	}
	switch {
	// The helper finds other kinds of isolation before a load. Here, that would
	// need privileges or files that the process can fill, such as mountinfo.
	case status.PIDNamespaces != ownPIDNamespaces:
		p.Reason = "Different pid namespace is unsupported"
	case status.Mixed:
		p.Reason = "Mixed process credentials are unsupported"
	case p.UID == 0:
		p.Reason = "Root-owned JVMs are unsupported"
	case p.GID == 0:
		p.Reason = "Root group JVMs are unsupported"
	case launchRefusal != "":
		p.Reason = launchRefusal
	case !startupComplete(procRoot, start):
		p.Reason = ReasonStarting
	default:
		p.Eligible = true
	}
	return p, nil
}

func identify(procRoot string, pid int, uid uint32, jar string, accounts *accountNames) (Application, error) {
	app := Application{
		Name: withoutVersion(strings.TrimSuffix(jar, jarSuffix)),
	}
	var err error
	if app.Service, err = readService(procRoot, pid); err != nil {
		return Application{}, err
	}
	if app.Service == "" {
		app.Account, err = accounts.name(uid)
	}
	return app, err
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

// HasAgentThread reports whether the JVM runs the Netdata extension. An
// application can use the name itself, which only prevents its own monitoring.
// It reads the threads in batches and checks all of them, because a missed agent
// could lead to a second load.
func HasAgentThread(procRoot string, pid int) bool {
	tasks := procfs.Path(procRoot, pid, "task")
	dir, err := os.Open(tasks)
	if err != nil {
		return false
	}
	defer dir.Close()
	for {
		threads, err := dir.ReadDir(procfsBatch)
		if err != nil {
			return false
		}
		for _, thread := range threads {
			name, err := os.ReadFile(filepath.Join(tasks, thread.Name(), "comm"))
			if err == nil && strings.TrimSpace(string(name)) == AgentThread {
				return true
			}
		}
	}
}
