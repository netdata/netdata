// SPDX-License-Identifier: GPL-3.0-or-later

// Package jvm describes the Java applications of this host. It needs no
// privileges. java.plugin lists the JVMs with it, and the helper repeats the
// same checks before a load.
package jvm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// Idle threads of a JVM that any account can see. The Netdata extension starts the
// first one. A launcher that has refused the application leaves its reason behind
// the prefix.
const (
	threadPrefix = "netdata-"
	AgentThread  = threadPrefix + "agent"
)

// ReasonStarting is the only Reason that ends without a restart of the JVM.
const ReasonStarting = "The JVM has just started. Netdata examines it when it has been running for 10 seconds."

const (
	// Unrelated processes can greatly outnumber JVMs, so procfs is read in batches.
	procfsBatch = 256
	// maxProcesses bounds the work and the size of one list.
	maxProcesses = 2048
	// Over-limit command lines are refused. A prefix is not the complete launch.
	maxCmdline = 64 << 10
)

// The launcher needs time to open the application JAR before the only load attempt.
// Age does not imply that the application is idle.
const StartupAge = 10 * time.Second

// tick is the unit of start times. Linux x86-64 reports them in USER_HZ.
const tick = time.Second / 100

// ErrHidden reports a procfs that hides the processes of other accounts.
var ErrHidden = errors.New("the Netdata account cannot see other processes, /proc is mounted with hidepid")

// ErrTooMany reports a host with more JVMs than one list can have.
var ErrTooMany = fmt.Errorf("more than %d Java processes", maxProcesses)

// Process is one JVM.
type Process struct {
	procfs.ID
	UID uint32
	GID uint32
	// JAR is the file name of the application, or empty when it is not known.
	JAR         string
	Application Application
	// Unit is the systemd unit file of the service. All instances of a template share
	// it. It is empty outside a service.
	Unit string
	// RunningUnit is the service itself, with its instance.
	RunningUnit string
	// Age is how long the process has been running. It is 0 when that is not known.
	Age time.Duration
	// Monitorable is set when Netdata could monitor the application, now or after a
	// restart with another launch.
	Monitorable bool
	// Eligible is unset with a Reason when the agent must not be loaded.
	Eligible bool
	Reason   string
	// AttachDisabled is set when only a launch option can load the agent.
	AttachDisabled bool
}

// BundledJava is the runtime that runs only the Attach client.
func BundledJava() string { return filepath.Join(buildinfo.StockDataDir, "java/runtime/bin/java") }

// BundledLauncher is the JAR that the launch option of Netdata names. It loads the
// agent when the JVM starts.
func BundledLauncher() string {
	return filepath.Join(buildinfo.StockDataDir, "java/netdata-java-start.jar")
}

// BundledStartFile has the launch option as a systemd environment file.
func BundledStartFile() string { return filepath.Join(buildinfo.StockDataDir, "java/start.env") }

// List describes every JVM.
func List(ctx context.Context, procRoot string) ([]Process, error) {
	var processes []Process
	err := Walk(ctx, procRoot, func(p Process) error {
		if len(processes) == maxProcesses {
			return ErrTooMany
		}
		processes = append(processes, p)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return processes, nil
}

// Walk describes one JVM after the other until visit returns an error. It skips
// processes that cannot be inspected, because they may have exited meanwhile.
func Walk(ctx context.Context, procRoot string, visit func(Process) error) error {
	if _, err := os.ReadFile(procfs.Path(procRoot, 1, "stat")); err != nil {
		return ErrHidden
	}
	own, err := ownNamespaces(procRoot)
	if err != nil {
		return err
	}
	dir, err := os.Open(procRoot)
	if err != nil {
		return err
	}
	defer dir.Close()
	accounts := accountNames{procRoot: procRoot}
	for {
		entries, err := dir.ReadDir(procfsBatch)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 {
				continue
			}
			p, err := inspect(procRoot, pid, own, &accounts)
			if err != nil || p == nil {
				continue
			}
			if err := visit(*p); err != nil {
				return err
			}
		}
	}
}

// PIDs returns the processes that are called java. It is much cheaper than a list, and
// shows when a new list would differ.
func PIDs(procRoot string) []int {
	dir, err := os.Open(procRoot)
	if err != nil {
		return nil
	}
	defer dir.Close()
	names, _ := dir.Readdirnames(-1)
	var pids []int
	for _, name := range names {
		if pid, err := strconv.Atoi(name); err == nil && isJava(procRoot, pid) {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids
}

func isJava(procRoot string, pid int) bool {
	comm, err := os.ReadFile(procfs.Path(procRoot, pid, "comm"))
	return err == nil && strings.TrimSpace(string(comm)) == "java"
}

// Inspect returns nil for processes other than application JVMs.
func Inspect(procRoot string, pid int) (*Process, error) {
	own, err := ownNamespaces(procRoot)
	if err != nil {
		return nil, err
	}
	return inspect(procRoot, pid, own, &accountNames{procRoot: procRoot})
}

func inspect(procRoot string, pid int, own namespaces, accounts *accountNames) (*Process, error) {
	if !isJava(procRoot, pid) {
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
	process := namespaces{
		pid:  status.PIDNamespaces,
		user: userNamespace(procfs.Path(procRoot, pid, "")),
	}
	launch := parseLaunch(cmdline)
	runningUnit, err := readUnit(procRoot, pid)
	if err != nil {
		return nil, err
	}
	unit := unitFile(runningUnit)
	application, err := identify(status.UID, launch.jar, unit, accounts)
	if err != nil {
		return nil, err
	}
	// Read last. A caller that already knows this start time can then rely on
	// everything above belonging to the same process.
	start, err := procfs.StartTime(procRoot, pid)
	if err != nil {
		return nil, err
	}

	ownerRefusal := refuseOwner(status, process, own)
	p := &Process{
		ID: procfs.ID{
			PID:       pid,
			StartTime: start,
		},
		UID:            status.UID,
		GID:            status.GID,
		JAR:            launch.jar,
		Application:    application,
		Unit:           unit,
		RunningUnit:    runningUnit,
		Age:            age(procRoot, start),
		Monitorable:    ownerRefusal == "" && application.Name != "",
		AttachDisabled: launch.attachDisabled,
	}
	switch {
	case ownerRefusal != "":
		p.Reason = ownerRefusal
	case launch.refusal != "":
		p.Reason = launch.refusal
	case p.Age < StartupAge:
		p.Reason = ReasonStarting
	default:
		p.Eligible = true
	}
	return p, nil
}

// namespaces tells namespaces apart without privileges.
type namespaces struct {
	pid  int
	user string
}

func ownNamespaces(procRoot string) (namespaces, error) {
	self := filepath.Join(procRoot, "self")
	status, err := procfs.ReadStatus(self)
	return namespaces{
		pid:  status.PIDNamespaces,
		user: userNamespace(self),
	}, err
}

// userNamespace returns the user IDs of the namespace. Only root can give another
// namespace all IDs of the host. The file is missing when the kernel has no user
// namespaces, and it has at most 340 lines.
func userNamespace(process string) string {
	const maxSize = 340 * len("4294967295 4294967295 4294967295\n")
	ids, _ := procfs.ReadBounded(filepath.Join(process, "uid_map"), int64(maxSize))
	return string(ids)
}

// refuseOwner explains why the owner of the process rules out a load. The helper
// finds other kinds of isolation before a load. Here, that would need privileges or
// files that the process can fill, such as mountinfo.
//
// In a user namespace, one account can own processes with the IDs of many. Without
// this check, such an account would get past every limit per account.
func refuseOwner(status procfs.Status, process, own namespaces) string {
	switch {
	case process.pid != own.pid:
		return "Different pid namespace is unsupported. Run the application without this isolation."
	case process.user != own.user:
		return "Different user namespace is unsupported. Run the application without this isolation."
	case status.Mixed:
		return "Mixed process credentials are unsupported. Run the application with one account."
	case status.UID == 0:
		return "Root-owned JVMs are unsupported. Run the application with another account."
	case status.GID == 0:
		return "Root group JVMs are unsupported. Run the application with another group."
	default:
		return ""
	}
}

func identify(uid uint32, jar, unit string, accounts *accountNames) (Application, error) {
	app := Application{
		Name:    applicationName(jar),
		Service: serviceName(unit),
	}
	var err error
	if app.Service == "" {
		app.Account, err = accounts.name(uid)
	}
	return app, err
}

// age returns how long a process has been running.
func age(procRoot string, start uint64) time.Duration {
	data, err := os.ReadFile(filepath.Join(procRoot, "uptime"))
	if err != nil {
		return 0
	}
	uptime, _, _ := strings.Cut(string(data), " ")
	seconds, err := strconv.ParseFloat(uptime, 64)
	if err != nil {
		return 0
	}
	// Both have two decimals, which a float holds only roughly.
	return max(0, time.Duration(math.Round(seconds*100))-time.Duration(start)) * tick
}

// Agent is what the threads of a JVM tell about the agent.
type Agent struct {
	// Running is set when the JVM runs the Netdata extension.
	Running bool
	// Refusal is the word of the launcher for why it has not loaded the agent.
	Refusal string
}

// ReadAgent looks for the threads of Netdata. An application can use their names
// itself, which only prevents its own monitoring. It reads the threads in batches
// and checks all of them, because a missed agent could lead to a second load.
func ReadAgent(procRoot string, pid int) Agent {
	tasks := procfs.Path(procRoot, pid, "task")
	dir, err := os.Open(tasks)
	if err != nil {
		return Agent{}
	}
	defer dir.Close()
	var agent Agent
	for {
		threads, err := dir.ReadDir(procfsBatch)
		if err != nil {
			return agent
		}
		for _, thread := range threads {
			comm, err := os.ReadFile(filepath.Join(tasks, thread.Name(), "comm"))
			if err != nil {
				continue
			}
			name := strings.TrimSpace(string(comm))
			if name == AgentThread {
				return Agent{Running: true}
			}
			if word, ok := strings.CutPrefix(name, threadPrefix); ok && protocol.IsLauncherRefusal(word) {
				agent.Refusal = word
			}
		}
	}
}
