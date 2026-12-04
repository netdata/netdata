// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bufio"
	"context"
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

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/shm"
)

func TestSHM(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SHM") != "1" {
		t.Skip("requires a privileged, quiet disposable guest with cgroup v2 and IPC namespaces")
	}
	worker := os.Getenv("NETDATA_EBPF_TEST_SHM_WORKER")
	require.NotEmpty(t, worker, "compile testdata/shm/workload.c and supply its path")

	makeGroup := func() string {
		t.Helper()
		group, err := os.MkdirTemp("/sys/fs/cgroup", "netdata-shm-")
		require.NoError(t, err, "use a writable cgroup v2 hierarchy")
		t.Cleanup(func() { require.NoError(t, os.Remove(group)) })
		return group
	}
	ownerGroup, peerGroup := makeGroup(), makeGroup()
	owner := startSHMWorker(t, worker, "owner", ownerGroup)
	peer := startSHMWorker(t, worker, "peer", ownerGroup, strconv.Itoa(owner.pid))

	host, err := shm.Open()
	require.NoError(t, err)
	defer host.Close()
	scoped, err := shm.OpenScoped()
	require.NoError(t, err)
	defer scoped.Close()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var pidNS unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &pidNS))
	observer := process.ProcReader{PIDNamespace: uint32(pidNS.Ino), TID: uint32(unix.Gettid())}
	require.NoError(t, scoped.SetWitnessReader(observer))

	phase := func(name string, actor shmWorker, group, cmd string, want shm.Snapshot, move bool) {
		t.Helper()
		pid := strconv.Itoa(actor.pid)
		statPath := filepath.Join("/proc", pid, "stat")
		_, err := os.ReadFile(statPath)
		require.NoError(t, err)
		if move {
			// Move after observing the process so the call must use the new group.
			require.NoError(t, os.WriteFile(filepath.Join(group, "cgroup.procs"), []byte(pid), 0))
		}
		members, err := os.ReadFile(filepath.Join(group, "cgroup.procs"))
		require.NoError(t, err)
		require.Contains(t, strings.Fields(string(members)), pid)
		var groupStat unix.Stat_t
		require.NoError(t, unix.Stat(group, &groupStat))

		hostBefore, err := host.Read()
		require.NoError(t, err)
		scopedBefore, err := scoped.Read()
		require.NoError(t, err)
		actor.run(t, cmd)
		hostAfter, err := host.Read()
		require.NoError(t, err)
		scopedAfter, err := scoped.Read()
		require.NoError(t, err)
		require.Equal(t, want, shmDelta(hostBefore, hostAfter), "%s host-only counts", name)
		require.Equal(t, want, shmDelta(scopedBefore, scopedAfter), "%s scoped host counts", name)

		_, err = os.ReadFile(statPath)
		require.NoError(t, err)
		batch, err := scoped.Drain()
		require.NoError(t, err)
		require.Zero(t, batch.Loss, "%s scope loss", name)
		require.Zero(t, batch.WitnessLoss, "%s proc witness loss", name)
		require.GreaterOrEqual(t, batch.Consumed, batch.Produced, "%s unread records", name)
		checkSHMEvents(t, batch.Events, observer, uint32(actor.pid), groupStat.Ino, want)
		t.Logf("%s: get=%d at=%d dt=%d ctl=%d, issuer PID %s in cgroup %d",
			name, want.Get, want.At, want.Dt, want.Ctl, pid, groupStat.Ino)
	}
	all := shm.Snapshot{Get: 1, At: 1, Dt: 1, Ctl: 1}
	phase("create and use segment", owner, ownerGroup, "s", all, false)
	phase("failed calls", peer, ownerGroup, "f", shm.Snapshot{Get: 1, At: 2, Dt: 3, Ctl: 4}, false)
	phase("use same segment after cgroup move", peer, peerGroup, "s", all, true)
	phase("remove segment", owner, ownerGroup, "r", shm.Snapshot{Ctl: 1}, false)
	if compat := os.Getenv("NETDATA_EBPF_TEST_SHM_COMPAT_WORKER"); compat != "" {
		checkSHMCompat(t, compat, host, scoped)
	}
}

func checkSHMCompat(t *testing.T, worker string, host shm.Reader, scoped shm.ScopedReader) {
	t.Helper()
	hostBefore, err := host.Read()
	require.NoError(t, err)
	scopedBefore, err := scoped.Read()
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), worker)
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWIPC}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "compat shmget and shmdt must both return EINVAL: %s", out)
	hostAfter, err := host.Read()
	require.NoError(t, err)
	scopedAfter, err := scoped.Read()
	require.NoError(t, err)
	require.Equal(t, hostBefore, hostAfter, "compat calls changed the host-only counters")
	require.Equal(t, scopedBefore, scopedAfter, "compat calls changed the scoped host counters")
	batch, err := scoped.Drain()
	require.NoError(t, err)
	require.Zero(t, batch.Loss)
	require.Zero(t, batch.WitnessLoss)
	require.GreaterOrEqual(t, batch.Consumed, batch.Produced)
	require.Empty(t, batch.Events, "compat calls produced scoped events")
	t.Log("compat shmget and shmdt returned EINVAL and produced no SHM counts or events")
}

func shmDelta(before, after shm.Snapshot) shm.Snapshot {
	return shm.Snapshot{
		Get: after.Get - before.Get,
		At:  after.At - before.At,
		Dt:  after.Dt - before.Dt,
		Ctl: after.Ctl - before.Ctl,
	}
}

func checkSHMEvents(t *testing.T, events []process.Event, observer process.ProcReader, pid uint32, cgroup uint64, want shm.Snapshot) {
	t.Helper()
	var first, last process.Event
	var got shm.Snapshot
	var lastCall uint64
	for _, event := range events {
		switch event.Kind {
		case process.ProcWitness:
			if event.Reader == observer && event.SubjectPID == pid {
				if first.Process.TGID == 0 {
					first = event
				}
				last = event
			}
			continue
		case process.ShmGet:
			got.Get++
		case process.ShmAt:
			got.At++
		case process.ShmDt:
			got.Dt++
		case process.ShmCtl:
			got.Ctl++
		default:
			t.Fatalf("unexpected SHM event kind %d", event.Kind)
		}
		require.Equal(t, pid, first.Process.TGID, "no process witness before the call")
		require.NotZero(t, first.Process.StartBootNS)
		require.Equal(t, first.Process, event.Process, "issuer identity")
		require.Equal(t, first.ImageID, event.ImageID, "issuer image")
		require.Equal(t, cgroup, event.CgroupID, "issuer's cgroup at entry")
		require.GreaterOrEqual(t, event.TimeNS, first.TimeNS)
		lastCall = event.TimeNS
	}
	require.Equal(t, want, got, "scoped event counts")
	require.Equal(t, first.Process, last.Process, "process identity across the observation")
	require.Equal(t, first.ImageID, last.ImageID, "process image across the observation")
	require.GreaterOrEqual(t, last.TimeNS, lastCall, "no process witness after the calls")
}

type shmWorker struct {
	pid    int
	input  io.WriteCloser
	output *bufio.Scanner
}

func startSHMWorker(t *testing.T, path string, args ...string) shmWorker {
	t.Helper()
	// Close stdin before canceling so a successful worker exits normally.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		_ = input.Close()
		if t.Failed() {
			cancel()
		}
		if err := cmd.Wait(); !t.Failed() {
			require.NoError(t, err, "%s", cmd)
		}
	})
	worker := shmWorker{pid: cmd.Process.Pid, input: input, output: bufio.NewScanner(output)}
	worker.expect(t, "ready")
	return worker
}

func (w shmWorker) run(t *testing.T, command string) {
	t.Helper()
	_, err := io.WriteString(w.input, command)
	require.NoError(t, err)
	w.expect(t, "done")
}

func (w shmWorker) expect(t *testing.T, response string) {
	t.Helper()
	require.True(t, w.output.Scan(), "worker PID %d: expected %q: %v", w.pid, response, w.output.Err())
	require.Equal(t, response, w.output.Text(), "worker PID %d", w.pid)
}
