// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/oomkill"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
)

func TestOOMKill(t *testing.T) {
	mode := os.Getenv("NETDATA_EBPF_TEST_OOMKILL")
	if mode == "" {
		t.Skip("requires a quiet, privileged disposable guest with cgroup v2 and the OOM fixture boot flag")
	}
	require.Contains(t, []string{"1", "pid-only"}, mode)
	cmdline, err := os.ReadFile("/proc/cmdline")
	require.NoError(t, err)
	require.Contains(t, strings.Fields(string(cmdline)), "netdata_oom_fixture=1",
		"boot a disposable guest explicitly for this OOM fixture")
	worker := os.Getenv("NETDATA_EBPF_TEST_OOMKILL_WORKER")
	require.NotEmpty(t, worker, "compile testdata/oomkill/workload.c and supply its path")

	const root = "/sys/fs/cgroup"
	var statfs unix.Statfs_t
	require.NoError(t, unix.Statfs(root, &statfs))
	require.EqualValues(t, unix.CGROUP2_SUPER_MAGIC, statfs.Type)
	writeOOMFixtureFile(t, root, "cgroup.subtree_control", "+memory")
	parent, err := os.MkdirTemp(root, "netdata-oom-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.Remove(parent)) })
	writeOOMFixtureFile(t, parent, "memory.max", "33554432") // 32 MiB for both worker leaves.
	writeOOMFixtureFile(t, parent, "memory.swap.max", "0")
	writeOOMFixtureFile(t, parent, "memory.oom.group", "0")
	writeOOMFixtureFile(t, parent, "cgroup.subtree_control", "+memory")
	source := makeOOMFixtureGroup(t, parent, "source")
	victim := makeOOMFixtureGroup(t, parent, "victim")

	host, err := oomkill.Open()
	require.NoError(t, err)
	defer host.Close()

	scoped, err := oomkill.OpenScoped()
	if mode == "pid-only" {
		if err == nil {
			scoped.Close()
		}
		require.ErrorIs(t, err, syscall.EOPNOTSUPP, "scoped coverage must reject the PID-only tracepoint")
		t.Logf("PID-only tracepoint rejected by scoped reader: %v", err)
	} else {
		require.NoError(t, err)
		defer scoped.Close()
	}

	var procReader process.ProcReader
	if mode != "pid-only" {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		var pidNS unix.Stat_t
		require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &pidNS))
		procReader = process.ProcReader{PIDNamespace: uint32(pidNS.Ino), TID: uint32(unix.Gettid())}
		require.NoError(t, scoped.SetWitnessReader(procReader))
	}

	hostBefore, err := host.Read()
	require.NoError(t, err)
	var scopedBefore uint64
	if mode != "pid-only" {
		scopedBefore, err = scoped.Read()
		require.NoError(t, err)
	}
	vmstatBefore := readOOMCounter(t, "/proc/vmstat", "oom_kill")
	parentLocal := filepath.Join(parent, "memory.events.local")
	sourceLocal := filepath.Join(source, "memory.events.local")
	victimLocal := filepath.Join(victim, "memory.events.local")
	parentOOMBefore := readOOMCounter(t, parentLocal, "oom")
	sourceKillsBefore := readOOMCounter(t, sourceLocal, "oom_kill")
	victimKillsBefore := readOOMCounter(t, victimLocal, "oom_kill")

	var victimPIDs []uint32
	for range 2 {
		victimPID, sourcePID := runOOMFixture(t, worker, victim, source, procReader.TID != 0)
		victimPIDs = append(victimPIDs, victimPID)
		t.Logf("OOM victim PID %d in %s, allocator PID %d in %s", victimPID, victim, sourcePID, source)
	}

	marks := uint64(len(victimPIDs))
	require.Equal(t, vmstatBefore+marks, readOOMCounter(t, "/proc/vmstat", "oom_kill"))
	require.GreaterOrEqual(t, readOOMCounter(t, parentLocal, "oom"), parentOOMBefore+marks)
	require.Equal(t, sourceKillsBefore, readOOMCounter(t, sourceLocal, "oom_kill"))
	require.Equal(t, victimKillsBefore+marks, readOOMCounter(t, victimLocal, "oom_kill"))
	hostAfter, err := host.Read()
	require.NoError(t, err)
	require.Equal(t, hostBefore+marks, hostAfter, "host-only victim marks")
	t.Logf("host-only victim marks: %d, matching vmstat and the victim cgroup", marks)
	if mode == "pid-only" {
		return
	}

	scopedAfter, err := scoped.Read()
	require.NoError(t, err)
	require.Equal(t, scopedBefore+marks, scopedAfter, "scoped reader host victim marks")

	var cgroup unix.Stat_t
	require.NoError(t, unix.Stat(victim, &cgroup))
	batch, err := scoped.Drain()
	require.NoError(t, err)
	require.Zero(t, batch.Loss, "OOM ring lost scope events")
	require.Zero(t, batch.WitnessLoss, "OOM ring lost proc witnesses")
	require.GreaterOrEqual(t, batch.Consumed, batch.Produced, "unread OOM scope events")
	checkOOMFixtureEvents(t, batch.Events, procReader, victimPIDs, cgroup.Ino)
}

func makeOOMFixtureGroup(t *testing.T, parent, name string) string {
	t.Helper()
	group := filepath.Join(parent, name)
	require.NoError(t, os.Mkdir(group, 0755))
	t.Cleanup(func() { require.NoError(t, os.Remove(group)) })
	return group
}

func writeOOMFixtureFile(t *testing.T, directory, file, value string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(directory, file), []byte(value), 0))
}

func readOOMCounter(t *testing.T, path, counter string) uint64 {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == counter {
			value, err := strconv.ParseUint(fields[1], 10, 64)
			require.NoError(t, err, "%s in %s", counter, path)
			return value
		}
	}
	t.Fatalf("missing counter %s in %s", counter, path)
	return 0
}

func runOOMFixture(t *testing.T, worker, victimGroup, sourceGroup string, witness bool) (uint32, uint32) {
	t.Helper()
	victim, output := startOOMFixtureWorker(t, worker, "victim", sourceGroup, "1000")
	require.True(t, output.Scan(), "victim did not finish touching memory: %v", output.Err())
	require.Equal(t, "ready", output.Text())
	proc := filepath.Join("/proc", strconv.Itoa(victim.Process.Pid))
	if witness {
		_, err := os.ReadFile(filepath.Join(proc, "stat"))
		require.NoError(t, err)
	}
	// The mark must use the victim's new group even though its memory was
	// charged to the source group and its proc witness was recorded there.
	moveOOMFixtureWorker(t, victimGroup, strconv.Itoa(victim.Process.Pid))

	source, _ := startOOMFixtureWorker(t, worker, "allocator", sourceGroup, "0")
	require.NoError(t, source.Wait(), "allocator must survive the OOM event")
	var exited *exec.ExitError
	require.True(t, errors.As(victim.Wait(), &exited), "victim must be killed")
	status := exited.Sys().(syscall.WaitStatus)
	require.True(t, status.Signaled())
	require.Equal(t, syscall.SIGKILL, status.Signal())
	_, err := os.ReadFile(filepath.Join(proc, "cgroup"))
	require.ErrorIs(t, err, os.ErrNotExist, "victim must be reaped before reading OOM events")
	return uint32(victim.Process.Pid), uint32(source.Process.Pid)
}

func startOOMFixtureWorker(t *testing.T, worker, role, group, score string) (*exec.Cmd, *bufio.Scanner) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, worker, role)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	pid := strconv.Itoa(cmd.Process.Pid)
	moveOOMFixtureWorker(t, group, pid)
	writeOOMFixtureFile(t, filepath.Join("/proc", pid), "oom_score_adj", score)
	_, err = io.WriteString(input, "g")
	require.NoError(t, err)
	return cmd, bufio.NewScanner(output)
}

func moveOOMFixtureWorker(t *testing.T, group, pid string) {
	t.Helper()
	writeOOMFixtureFile(t, group, "cgroup.procs", pid)
	members, err := os.ReadFile(filepath.Join(group, "cgroup.procs"))
	require.NoError(t, err)
	require.Contains(t, strings.Fields(string(members)), pid)
}

func checkOOMFixtureEvents(t *testing.T, events []process.Event, reader process.ProcReader, victims []uint32, cgroup uint64) {
	t.Helper()
	witnesses := make(map[uint32]process.Event)
	var observed []uint32
	for _, event := range events {
		switch event.Kind {
		case process.ProcWitness:
			if event.Reader == reader {
				witnesses[event.SubjectPID] = event
			}
		case process.OOMVictim:
			pid := event.Process.TGID
			witness, ok := witnesses[pid]
			require.True(t, ok, "no live witness before OOM mark for PID %d", pid)
			require.NotZero(t, witness.Process.StartBootNS)
			require.Equal(t, witness.Process, event.Process, "victim lifetime")
			require.Equal(t, witness.ImageID, event.ImageID, "victim executable generation")
			require.Equal(t, cgroup, event.CgroupID, "victim's cgroup at the mark")
			require.GreaterOrEqual(t, event.TimeNS, witness.TimeNS)
			observed = append(observed, pid)
		default:
			t.Fatalf("unexpected OOM scope event kind %d", event.Kind)
		}
	}
	require.Equal(t, victims, observed, "every victim mark in the same cgroup interval")
}
