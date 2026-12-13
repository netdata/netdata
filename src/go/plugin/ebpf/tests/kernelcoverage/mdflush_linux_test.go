// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/mdflush"
)

func TestMDFlush(t *testing.T) {
	switch os.Getenv("NETDATA_EBPF_TEST_MDFLUSH") {
	case "absent-target":
		_, err := os.Stat("/proc/mdstat")
		require.ErrorIs(t, err, os.ErrNotExist, "use a guest with MD unloaded")
		require.NoError(t, mdflush.Require())
		reader, err := mdflush.Open()
		if reader != nil {
			reader.Close()
		}
		require.ErrorContains(t, err, "neither md_submit_bio nor md_make_request is available")
		return
	case "1":
	default:
		t.Skip("requires a quiet, privileged disposable guest with tracefs and explicitly supplied MD arrays")
	}

	type fixture struct {
		file   *os.File
		device mdflush.Device
	}
	arrays := filepath.SplitList(os.Getenv("NETDATA_EBPF_TEST_MDFLUSH_ARRAYS"))
	require.GreaterOrEqual(t, len(arrays), 2, "supply at least two disposable whole MD arrays")
	fixtures := make([]fixture, 0, len(arrays))
	devices := make(map[mdflush.Device]uint64, len(arrays))
	for _, path := range arrays {
		file, device := openMDFlushFixture(t, path, false)
		_, exists := devices[device]
		require.False(t, exists, "array repeated: %s", path)
		devices[device] = 0
		fixtures = append(fixtures, fixture{file: file, device: device})
	}
	var partition fixture
	if path := os.Getenv("NETDATA_EBPF_TEST_MDFLUSH_PARTITION"); path != "" {
		partition.file, partition.device = openMDFlushFixture(t, path, true)
		_, exists := devices[partition.device]
		require.True(t, exists, "also supply the partition's whole MD array")
	}

	reader, err := mdflush.Open()
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	checkMDFlushCounts(t, reader, devices)
	trace := setupMDFlushTrace(t, devices)

	for i, array := range fixtures {
		count := uint64(13 + i*4)
		checkMDFlushEvent(t, trace, array.file, array.device, count)
		devices[array.device] += count
		checkMDFlushCounts(t, reader, devices)
	}
	if partition.file != nil {
		const count = 7
		checkMDFlushEvent(t, trace, partition.file, partition.device, count)
		devices[partition.device] += count
		checkMDFlushCounts(t, reader, devices)
	}

	first := fixtures[0]
	require.NoError(t, reader.Forget(first.device))
	checkMDFlushEvent(t, trace, first.file, first.device, 3)
	devices[first.device] = 0
	checkMDFlushCounts(t, reader, devices)
	checkMDFlushEvent(t, trace, first.file, first.device, 5)
	devices[first.device] = 5
	checkMDFlushCounts(t, reader, devices)
}

func openMDFlushFixture(t *testing.T, path string, wantPartition bool) (*os.File, mdflush.Device) {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, file.Close()) })

	var st unix.Stat_t
	require.NoError(t, unix.Fstat(int(file.Fd()), &st))
	require.EqualValues(t, unix.S_IFBLK, st.Mode&unix.S_IFMT, "%s must be a block device", path)
	sysfsPath := fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(st.Rdev), unix.Minor(st.Rdev))
	sysfsPath, err = filepath.EvalSymlinks(sysfsPath)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(sysfsPath, "partition"))
	if wantPartition {
		require.NoError(t, err, "%s must be an MD partition", path)
		sysfsPath = filepath.Dir(sysfsPath)
	} else {
		require.ErrorIs(t, err, os.ErrNotExist, "%s must be a whole MD array", path)
	}
	stat, err := os.Stat(filepath.Join(sysfsPath, "md"))
	require.NoError(t, err, "%s must belong to a real MD array", path)
	require.True(t, stat.IsDir())
	raw, err := os.ReadFile(filepath.Join(sysfsPath, "dev"))
	require.NoError(t, err)
	var device mdflush.Device
	_, err = fmt.Sscanf(string(raw), "%d:%d", &device.Major, &device.Minor)
	require.NoError(t, err)
	return file, device
}

func checkMDFlushCounts(t *testing.T, reader mdflush.Reader, devices map[mdflush.Device]uint64) {
	t.Helper()
	for device, want := range devices {
		actual, err := reader.Count(device)
		require.NoError(t, err)
		require.Equal(t, want, actual, "preflushes on %d:%d", device.Major, device.Minor)
	}
}

func setupMDFlushTrace(t *testing.T, devices map[mdflush.Device]uint64) string {
	t.Helper()
	instance := fmt.Sprintf("/sys/kernel/tracing/instances/netdata-mdflush-%d", os.Getpid())
	require.NoError(t, os.Mkdir(instance, 0700))
	t.Cleanup(func() { require.NoError(t, os.Remove(instance)) })
	setMDFlushTrace(t, instance, "tracing_on", "0")
	var clauses []string
	for device := range devices {
		// The tracepoint's dev_t uses Linux's 20-bit minor encoding.
		clauses = append(clauses, fmt.Sprintf("dev == %d", device.Major<<20|device.Minor))
	}
	setMDFlushTrace(t, instance, "events/block/block_bio_queue/filter", strings.Join(clauses, " || "))
	setMDFlushTrace(t, instance, "events/block/block_bio_queue/enable", "1")
	return instance
}

func checkMDFlushEvent(t *testing.T, instance string, file *os.File, device mdflush.Device, count uint64) {
	t.Helper()
	setMDFlushTrace(t, instance, "trace", "\n")
	setMDFlushTrace(t, instance, "tracing_on", "1")
	for range count {
		require.NoError(t, file.Sync())
	}
	setMDFlushTrace(t, instance, "tracing_on", "0")

	raw, err := os.ReadFile(filepath.Join(instance, "trace"))
	require.NoError(t, err)
	target := fmt.Sprintf("%d,%d", device.Major, device.Minor)
	var preflushes uint64
	var hasStats bool
	for line := range strings.SplitSeq(string(raw), "\n") {
		if stats, found := strings.CutPrefix(line, "# entries-in-buffer/entries-written: "); found {
			var buffered, written uint64
			_, err := fmt.Sscanf(stats, "%d/%d", &buffered, &written)
			require.NoError(t, err)
			require.Equal(t, written, buffered, "ftrace lost events")
			hasStats = true
		}
		_, body, found := strings.Cut(line, "block_bio_queue: ")
		if !found {
			continue
		}
		fields := strings.Fields(body)
		require.GreaterOrEqual(t, len(fields), 2, "unexpected block_bio_queue format: %s", line)
		if strings.HasPrefix(fields[1], "F") {
			require.Equal(t, target, fields[0], "unexpected array preflush")
			preflushes++
		}
	}
	require.True(t, hasStats, "ftrace buffer statistics missing")
	require.Equal(t, count, preflushes, "block_bio_queue preflushes from %s", file.Name())
	t.Logf("%s generated %d independently traced preflushes on %s", file.Name(), count, target)
}

func setMDFlushTrace(t *testing.T, instance, path, value string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(instance, path), []byte(value), 0600))
}
