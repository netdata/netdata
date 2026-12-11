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
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/swap"
)

func TestSwap(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_SWAP") != "1" {
		t.Skip("requires a quiet, privileged disposable guest with cgroup v2 and idle swap")
	}
	worker := os.Getenv("NETDATA_EBPF_TEST_SWAP_WORKER")
	require.NotEmpty(t, worker, "compile testdata/swap/workload.c and supply its path")
	raw, err := os.ReadFile("/proc/swaps")
	require.NoError(t, err)
	entries := strings.Split(strings.TrimSpace(string(raw)), "\n")
	require.Len(t, entries, 2, "configure one idle swap device")
	device := strings.Fields(entries[1])
	require.Len(t, device, 5)
	require.Equal(t, "0", device[3], "swap device already in use")

	raw, err = os.ReadFile("/sys/module/zswap/parameters/enabled")
	zswapEnabled := os.Getenv("NETDATA_EBPF_TEST_SWAP_ZSWAP") == "1"
	cases := map[string][2]string{
		"backing": {"pswpin", "pswpout"},
		"zero":    {"swpin_zero", "swpout_zero"},
	}
	switch {
	case zswapEnabled:
		require.NoError(t, err)
		require.Equal(t, "Y", strings.TrimSpace(string(raw)), "enable zswap in the guest")
		cases = map[string][2]string{"zswap": {"zswpin", "zswpout"}}
	case err == nil:
		require.Equal(t, "N", strings.TrimSpace(string(raw)), "disable zswap in the guest")
	default:
		require.ErrorIs(t, err, os.ErrNotExist)
	}

	for name, keys := range cases {
		t.Run(name, func(t *testing.T) {
			checkNativeSwap(t, worker, name, keys[0], keys[1])
		})
	}
}

func checkNativeSwap(t *testing.T, worker, mode, readKey, writeKey string) {
	t.Helper()
	group, err := os.MkdirTemp("/sys/fs/cgroup", "netdata-swap-")
	require.NoError(t, err, "use a writable cgroup v2 hierarchy")
	t.Cleanup(func() { require.NoError(t, os.Remove(group)) })
	require.NoError(t, os.WriteFile(filepath.Join(group, "cgroup.subtree_control"), []byte("+memory"), 0))
	makeGroup := func(name string) string {
		path := filepath.Join(group, name)
		require.NoError(t, os.Mkdir(path, 0755))
		t.Cleanup(func() { require.NoError(t, os.Remove(path)) })
		return path
	}
	owner, reclaimGroup, faultGroup := makeGroup("owner"), makeGroup("reclaimer"), makeGroup("fault")
	var ownerStat unix.Stat_t
	require.NoError(t, unix.Stat(owner, &ownerStat))
	memory := startSwapWorker(t, worker, "memory", owner, mode)
	reclaim := startSwapWorker(t, worker, "reclaim", reclaimGroup, owner)

	host, err := swap.Open()
	require.NoError(t, err)
	defer host.Close()
	scoped, err := swap.OpenScoped()
	require.NoError(t, err)
	defer scoped.Close()
	require.NoError(t, scoped.CgroupAttribution(), "the workload ownership test requires a supported folio charge layout")

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var pidNS unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/pid", &pidNS))
	procReader := process.ProcReader{PIDNamespace: uint32(pidNS.Ino), TID: uint32(unix.Gettid())}
	require.NoError(t, scoped.SetWitnessReader(procReader))

	type phase struct {
		actor  swapWorker
		group  string
		kind   process.EventKind
		vmstat string
	}
	run := func(p phase, pages uint64) uint64 {
		t.Helper()
		pid := strconv.Itoa(p.actor.pid)
		members, err := os.ReadFile(filepath.Join(p.group, "cgroup.procs"))
		require.NoError(t, err)
		require.Contains(t, strings.Fields(string(members)), pid, "swap actor's current cgroup")
		// Record a proc witness before the call, while the actor still waits.
		_, err = os.ReadFile(filepath.Join("/proc", pid, "stat"))
		require.NoError(t, err)

		hostBefore, err := host.Read()
		require.NoError(t, err)
		scopeBefore, err := scoped.Read()
		require.NoError(t, err)
		vmstatBefore := readSwapVMStat(t)
		require.Contains(t, vmstatBefore, p.vmstat, "use a kernel with the selected swap vmstat counter")
		p.actor.run(t)
		var want swap.Snapshot
		if p.kind == process.SwapWrite {
			raw, err := os.ReadFile(filepath.Join(owner, "memory.swap.current"))
			require.NoError(t, err)
			bytes, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
			require.NoError(t, err)
			require.Positive(t, bytes, "proactive reclaim produced no swap entries")
			require.Zero(t, bytes%uint64(os.Getpagesize()))
			pages = bytes / uint64(os.Getpagesize())
			want.WriteCalls = pages
		} else {
			want.ReadCalls = pages
		}

		vmstatAfter := readSwapVMStat(t)
		vmstatBefore[p.vmstat] += pages
		require.Equal(t, vmstatBefore, vmstatAfter, "vmstat after %s", p.vmstat)
		hostAfter, err := host.Read()
		require.NoError(t, err)
		scopeAfter, err := scoped.Read()
		require.NoError(t, err)
		require.Equal(t, want, swapDelta(hostBefore, hostAfter), "host-only counters")
		require.Equal(t, want, swapDelta(scopeBefore, scopeAfter), "scoped reader host counters")

		events := drainSwapPhase(t, scoped.Drain)
		checkSwapEvents(t, events, p.kind, pages, ownerStat.Ino, uint32(p.actor.pid), procReader)
		t.Logf("%s: %d calls and vmstat %s=%d, caller PID %s in %s, folio owner %d",
			mode, pages, p.vmstat, pages, pid, filepath.Base(p.group), ownerStat.Ino)
		return pages
	}

	pages := run(phase{
		actor:  reclaim,
		group:  reclaimGroup,
		kind:   process.SwapWrite,
		vmstat: writeKey,
	}, 0)
	require.NoError(t, os.WriteFile(filepath.Join(faultGroup, "cgroup.procs"), []byte(strconv.Itoa(memory.pid)), 0))
	run(phase{
		actor:  memory,
		group:  faultGroup,
		kind:   process.SwapRead,
		vmstat: readKey,
	}, pages)
}

func swapDelta(before, after swap.Snapshot) swap.Snapshot {
	return swap.Snapshot{
		ReadCalls:  after.ReadCalls - before.ReadCalls,
		WriteCalls: after.WriteCalls - before.WriteCalls,
	}
}

func readSwapVMStat(t *testing.T) map[string]uint64 {
	t.Helper()
	raw, err := os.ReadFile("/proc/vmstat")
	require.NoError(t, err)
	values := make(map[string]uint64)
	for line := range strings.SplitSeq(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		switch fields[0] {
		case "pswpin", "pswpout", "swpin_zero", "swpout_zero", "zswpin", "zswpout":
			value, err := strconv.ParseUint(fields[1], 10, 64)
			require.NoError(t, err)
			values[fields[0]] = value
		}
	}
	require.Contains(t, values, "pswpin")
	require.Contains(t, values, "pswpout")
	return values
}

func drainSwapPhase(t *testing.T, drain func() (process.Batch, error)) []process.Event {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var events []process.Event
	var fence uint64
	for first := true; time.Now().Before(deadline); first = false {
		batch, err := drain()
		require.NoError(t, err)
		require.Zero(t, batch.Loss, "swap ring lost events")
		require.Zero(t, batch.WitnessLoss, "swap ring lost proc witnesses")
		if first {
			fence = batch.Produced
		}
		events = append(events, batch.Events...)
		if batch.Consumed >= fence {
			return events
		}
		if len(batch.Events) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	t.Fatal("timed out draining swap ring")
	return nil
}

func checkSwapEvents(t *testing.T, events []process.Event, kind process.EventKind, count, owner uint64,
	pid uint32, reader process.ProcReader,
) {
	t.Helper()
	var witness process.Event
	var calls uint64
	for _, event := range events {
		switch event.Kind {
		case process.ProcWitness:
			if event.SubjectPID == pid && event.Reader == reader {
				witness = event
			}
		case process.SwapRead, process.SwapWrite:
			require.Equal(t, kind, event.Kind)
			require.Equal(t, pid, witness.Process.TGID, "no verified actor identity before its first swap event")
			require.NotZero(t, witness.Process.StartBootNS)
			require.Equal(t, witness.Process, event.Process)
			require.Equal(t, witness.ImageID, event.ImageID)
			require.GreaterOrEqual(t, event.TimeNS, witness.TimeNS)
			require.Equal(t, owner, event.CgroupID, "swap event must use the charged folio's owner")
			calls++
		}
	}
	require.Equal(t, count, calls, "scoped swap events")
}

type swapWorker struct {
	pid    int
	input  io.WriteCloser
	output *bufio.Scanner
}

func startSwapWorker(t *testing.T, path string, args ...string) swapWorker {
	t.Helper()
	// The test context is canceled before cleanup can close the worker's stdin.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	require.NoError(t, err)
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	t.Cleanup(func() {
		defer cancel()
		_ = input.Close()
		if t.Failed() {
			cancel()
		}
		if cmd.Process != nil {
			err := cmd.Wait()
			if !t.Failed() {
				require.NoError(t, err, "%s", cmd)
			}
		}
	})
	require.NoError(t, cmd.Start())
	worker := swapWorker{pid: cmd.Process.Pid, input: input, output: bufio.NewScanner(output)}
	worker.expect(t, "ready")
	return worker
}

func (w swapWorker) run(t *testing.T) {
	t.Helper()
	_, err := io.WriteString(w.input, "g")
	require.NoError(t, err)
	w.expect(t, "done")
}

func (w swapWorker) expect(t *testing.T, response string) {
	t.Helper()
	require.True(t, w.output.Scan(), "worker PID %d: expected %q: %v", w.pid, response, w.output.Err())
	require.Equal(t, response, w.output.Text(), "worker PID %d", w.pid)
}
