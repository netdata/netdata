// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && !amd64 && !arm64 && cgo && netdata_ebpf_libbpf

package cachestat

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestReleasedHostAttachment(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_CACHESTAT_ATTACH") != "1" {
		t.Skip("set NETDATA_EBPF_TEST_CACHESTAT_ATTACH=1 on a disposable VM with an ext4 TMPDIR")
	}
	dir := t.TempDir()
	fdsBefore, err := os.ReadDir("/proc/self/fd")
	require.NoError(t, err)
	t.Cleanup(func() {
		fdsAfter, err := os.ReadDir("/proc/self/fd")
		require.NoError(t, err)
		assert.Len(t, fdsAfter, len(fdsBefore), "closing the reader must restore the descriptor count")
	})

	reader, err := Open(false)
	require.NoError(t, err)
	defer reader.Close()

	before, err := reader.Read()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "pages"), make([]byte, 16*os.Getpagesize()), 0o600))
	after, err := reader.Read()
	require.NoError(t, err)
	require.Greater(t, after.AddToPageCacheLru, before.AddToPageCacheLru)
}

func TestReleasedThreadCountersWithOfflineCPU(t *testing.T) {
	target := os.Getenv("NETDATA_EBPF_TEST_OFFLINE_CPU")
	if target == "" {
		t.Skip("set NETDATA_EBPF_TEST_OFFLINE_CPU in a disposable hotplug VM")
	}
	cpu, err := strconv.Atoi(target)
	require.NoError(t, err)
	require.Positive(t, cpu)

	const cpuDir = "/sys/devices/system/cpu/"
	possible, err := os.ReadFile(cpuDir + "possible")
	require.NoError(t, err)
	cpus := strings.TrimSpace(string(possible))
	require.Equal(t, strconv.Itoa(cpu), cpus[strings.LastIndexAny(cpus, ",-")+1:], "select the last possible CPU")
	onlinePath := fmt.Sprintf("%scpu%d/online", cpuDir, cpu)
	state, err := os.ReadFile(onlinePath)
	require.NoError(t, err)
	require.Equal(t, "0", strings.TrimSpace(string(state)), "the CPU must start offline")

	reader, err := Open(true)
	require.NoError(t, err)
	defer reader.Close()
	threads := reader.(ThreadReader)

	var original unix.CPUSet
	require.NoError(t, unix.SchedGetaffinity(0, &original))
	require.NoError(t, os.WriteFile(onlinePath, []byte("1"), 0))
	t.Cleanup(func() { assert.NoError(t, os.WriteFile(onlinePath, []byte("0"), 0)) })

	// Shell builtins keep all writes on one TID. The acknowledgements let us
	// sample that TID while it is idle on either side of the hotplug.
	worker := exec.Command("sh", "-ec", `echo ready; while IFS= read -r name; do printf x > "$name"; echo done; done`)
	worker.Dir = t.TempDir()
	worker.Stderr = os.Stderr
	input, err := worker.StdinPipe()
	require.NoError(t, err)
	output, err := worker.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, worker.Start())
	defer func() {
		assert.NoError(t, input.Close())
		assert.NoError(t, worker.Wait())
	}()
	replies := bufio.NewReader(output)
	expect := func(want string) {
		t.Helper()
		line, err := replies.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, want+"\n", line)
	}
	expect("ready")
	writePage := func(name string) {
		t.Helper()
		_, err := fmt.Fprintln(input, name)
		require.NoError(t, err)
		expect("done")
	}

	pid := worker.Process.Pid
	sample := func() PIDSnapshot {
		t.Helper()
		rows, err := threads.ReadPIDs()
		require.NoError(t, err)
		for _, row := range rows {
			if row.TID == uint32(pid) {
				return row
			}
		}
		t.Fatalf("no cachestat row for worker %d", pid)
		return PIDSnapshot{}
	}

	var pinned unix.CPUSet
	pinned.Set(cpu)
	require.NoError(t, unix.SchedSetaffinity(pid, &pinned))
	require.NoError(t, threads.DeleteTID(uint32(pid))) // Discard any activity from shell startup.
	writePage("first")
	before := sample()
	require.Equal(t, uint32(pid), before.TGID)
	require.NotZero(t, before.Created)
	require.NotEmpty(t, before.Comm)
	require.Positive(t, before.Counters.AddToPageCacheLru)

	require.NoError(t, unix.SchedSetaffinity(pid, &original))
	require.NoError(t, os.WriteFile(onlinePath, []byte("0"), 0))
	require.Equal(t, before, sample(), "the offline slot owns the worker's identity and initial counters")

	writePage("second")
	after := sample()
	require.Equal(t, before.Created, after.Created)
	require.Equal(t, before.TGID, after.TGID)
	require.Equal(t, before.Comm, after.Comm)
	require.Greater(t, after.Counters.AddToPageCacheLru, before.Counters.AddToPageCacheLru)
}
