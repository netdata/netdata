// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/disk"
)

const diskReadSize = 64 * 1024

type diskFixture struct {
	fd     int
	device disk.Device
	sysfs  string
}

func TestDiskLatency(t *testing.T) {
	mode := os.Getenv("NETDATA_EBPF_TEST_DISK")
	switch mode {
	case "no-diskseq", "no-flush-flag":
		_, err := os.Stat("/sys/kernel/btf/vmlinux")
		require.NoError(t, err, "use a BTF-enabled guest without the requested feature")
		reader, err := disk.Open()
		if reader != nil {
			t.Cleanup(reader.Close)
		}
		require.Nil(t, reader)
		require.ErrorIs(t, err, unix.EOPNOTSUPP)
		if mode == "no-diskseq" {
			require.ErrorContains(t, err, "gendisk.diskseq")
		} else {
			require.ErrorContains(t, err, "__RQF_FLUSH_SEQ")
		}
		return
	case "1":
	default:
		t.Skip("requires a quiet, privileged disposable guest with explicitly supplied whole block devices")
	}
	paths := filepath.SplitList(os.Getenv("NETDATA_EBPF_TEST_DISK_DEVICES"))
	require.Len(t, paths, 2, "supply two idle whole block devices with room for direct reads")
	first, second := openDiskFixture(t, paths[0]), openDiskFixture(t, paths[1])
	require.NotEqual(t, first.device, second.device)

	fixtures := []diskFixture{first, second}
	wantCounts := []int{2, 5}
	batchPath := os.Getenv("NETDATA_EBPF_TEST_DISK_BATCH")
	if batchPath != "" {
		batch := openDiskFixture(t, batchPath)
		require.NotEqual(t, first.device, batch.device)
		require.NotEqual(t, second.device, batch.device)
		fixtures = append(fixtures, batch)
		wantCounts = append(wantCounts, 1)
	}

	reader, err := disk.Open()
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	baseline := make([]disk.Snapshot, len(fixtures))
	for i, fixture := range fixtures {
		baseline[i], err = reader.Read(fixture.device)
		require.NoError(t, err)
	}

	traceDir := startDiskTrace(t, batchPath != "")
	buffer, err := unix.Mmap(-1, 0, diskReadSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(buffer)) })
	read := func(t *testing.T, device diskFixture, offset int64) {
		t.Helper()
		n, readErr := unix.Pread(device.fd, buffer, offset)
		require.NoError(t, readErr)
		require.Equal(t, len(buffer), n)
	}

	for i := 0; i < wantCounts[1]; i++ {
		read(t, second, int64(1024*1024+i*diskReadSize))
	}
	shortTransfer := os.Getenv("NETDATA_EBPF_TEST_DISK_SHORT_TRANSFER") == "1"
	if shortTransfer {
		require.True(t, t.Run("short transfer", func(t *testing.T) {
			enableDiskShortTransfer(t, first)
			read(t, first, 2*1024*1024) // Prime scsi_debug's every-second-command injection.
			read(t, first, 3*1024*1024)
		}))
	} else {
		read(t, first, 2*1024*1024)
		read(t, first, 3*1024*1024)
	}
	if batchPath != "" {
		read(t, fixtures[2], 1024*1024)
	}
	writeDiskTestFile(t, traceDir, "tracing_on", "0")
	trace, err := os.ReadFile(filepath.Join(traceDir, "trace"))
	require.NoError(t, err)

	for i, fixture := range fixtures {
		durations, requeues, issues := diskTraceDurations(t, string(trace), fixture.device)
		if i == 0 && shortTransfer {
			require.Equal(t, 3, issues, "%s", trace)
			require.Equal(t, 1, requeues, "%s", trace)
			require.Len(t, durations, 2, "%s", trace)
			require.Greater(t, durations[1], durations[0]*3/2, "configure the test fixture with a stable service delay")
		}
		if i == 2 {
			batchCompletion := regexp.MustCompile(`blk_mq_end_request_batch <-nvme_irq[^\n]*\n[^\n]*block_rq_complete: ` +
				fmt.Sprintf("%d,%d ", fixture.device.Major, fixture.device.Minor))
			traces, err := filepath.Glob(filepath.Join(traceDir, "per_cpu", "cpu*", "trace"))
			require.NoError(t, err)
			var found bool
			for _, path := range traces {
				cpuTrace, err := os.ReadFile(path)
				require.NoError(t, err)
				if batchCompletion.Match(cpuTrace) {
					found = true
					break
				}
			}
			require.True(t, found, "expected the NVMe batch and device completion on the same CPU: %s", trace)
		}
		require.Len(t, durations, wantCounts[i], "%s", trace)
		after, readErr := reader.Read(fixture.device)
		require.NoError(t, readErr)
		checkDiskTiming(t, baseline[i], after, durations)
		idle, readErr := reader.Read(fixture.device)
		require.NoError(t, readErr)
		require.Equal(t, after, idle, "idle reads must preserve values")
		t.Logf("%d:%d seq=%d issues=%d requeues=%d completions=%d oracle=%v",
			fixture.device.Major, fixture.device.Minor, fixture.device.Sequence, issues, requeues, len(durations), durations)
	}

	require.NoError(t, reader.Forget(first.device))
	fresh, err := reader.Read(first.device)
	require.NoError(t, err)
	require.Zero(t, fresh.Buckets, "a re-enrolled device starts with zero buckets")
	require.Zero(t, fresh.SumNanoseconds)
	read(t, first, 4*1024*1024)
	next, err := reader.Read(first.device)
	require.NoError(t, err)
	var count uint64
	for _, bucket := range next.Buckets {
		count += bucket
	}
	require.EqualValues(t, 1, count)

	if shortTransfer {
		checkDiskEnrollmentDuringRequest(t, reader, first, buffer, traceDir)
	}
}

func checkDiskEnrollmentDuringRequest(t *testing.T, reader disk.Reader, fixture diskFixture, buffer []byte, traceDir string) {
	t.Helper()
	driver := "/sys/bus/pseudo/drivers/scsi_debug"
	delayPath := filepath.Join(driver, "ndelay")
	oldDelay, err := os.ReadFile(delayPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.WriteFile(delayPath, oldDelay, 0600)) })
	writeDiskTestFile(t, driver, "ndelay", "750000000")

	writeDiskTestFile(t, traceDir, "trace", "")
	writeDiskTestFile(t, traceDir, "tracing_on", "1")
	type directRead struct {
		bytes int
		err   error
	}
	outcome := make(chan directRead, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		n, readErr := unix.Pread(fixture.fd, buffer, 5*1024*1024)
		outcome <- directRead{bytes: n, err: readErr}
	}()
	defer func() { <-done }()

	issue := fmt.Sprintf("block_rq_issue: %d,%d ", fixture.device.Major, fixture.device.Minor)
	require.Eventually(t, func() bool {
		raw, readErr := os.ReadFile(filepath.Join(traceDir, "trace"))
		return readErr == nil && strings.Contains(string(raw), issue)
	}, 500*time.Millisecond, 5*time.Millisecond, "wait for the issue before forgetting its device")
	require.NoError(t, reader.Forget(fixture.device))
	before, err := reader.Read(fixture.device)
	require.NoError(t, err)
	require.Zero(t, before)

	result := <-outcome
	require.NoError(t, result.err)
	require.Equal(t, len(buffer), result.bytes)
	after, err := reader.Read(fixture.device)
	require.NoError(t, err)
	require.Equal(t, disk.Snapshot{Dropped: 1}, after, "a request spanning enrollment must not enter the distribution")
	t.Logf("%d:%d one older request dropped after re-enrollment", fixture.device.Major, fixture.device.Minor)
}

func openDiskFixture(t *testing.T, path string) diskFixture {
	t.Helper()
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	var stat unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &stat))
	require.EqualValues(t, unix.S_IFBLK, stat.Mode&unix.S_IFMT, "%s must be a block device", path)

	dev := disk.Device{Major: unix.Major(stat.Rdev), Minor: unix.Minor(stat.Rdev)}
	sysfs := fmt.Sprintf("/sys/dev/block/%d:%d", dev.Major, dev.Minor)
	_, err = os.Stat(filepath.Join(sysfs, "partition"))
	require.ErrorIs(t, err, os.ErrNotExist, "%s must be a whole block device", path)
	raw, err := os.ReadFile(filepath.Join(sysfs, "diskseq"))
	require.NoError(t, err)
	dev.Sequence, err = strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
	require.NoError(t, err)
	return diskFixture{fd: fd, device: dev, sysfs: sysfs}
}

func enableDiskShortTransfer(t *testing.T, fixture diskFixture) {
	t.Helper()
	model, err := os.ReadFile(filepath.Join(fixture.sysfs, "device", "model"))
	require.NoError(t, err)
	require.Equal(t, "scsi_debug", strings.TrimSpace(string(model)))
	driver := "/sys/bus/pseudo/drivers/scsi_debug"
	for _, name := range []string{"opts", "every_nth"} {
		raw, readErr := os.ReadFile(filepath.Join(driver, name))
		require.NoError(t, readErr)
		prev, parseErr := strconv.ParseUint(strings.TrimSpace(string(raw)), 0, 64)
		require.NoError(t, parseErr)
		require.Zero(t, prev, "start with the scsi_debug fault controls unset")
	}
	stats, err := os.ReadFile(filepath.Join(driver, "statistics"))
	require.NoError(t, err)
	require.Equal(t, "1", strings.TrimSpace(string(stats)), "load scsi_debug with statistics=1")
	t.Cleanup(func() {
		writeDiskTestFile(t, driver, "every_nth", "0")
		writeDiskTestFile(t, driver, "opts", "0")
	})
	// SDEBUG_OPT_SHORT_TRANSFER truncates each selected read to half of its sectors.
	writeDiskTestFile(t, driver, "opts", "256")
	writeDiskTestFile(t, driver, "every_nth", "2")
}

func startDiskTrace(t *testing.T, batch bool) string {
	t.Helper()
	instance := fmt.Sprintf("/sys/kernel/tracing/instances/netdata-disk-%d", os.Getpid())
	require.NoError(t, os.Mkdir(instance, 0700))
	t.Cleanup(func() {
		writeDiskTestFile(t, instance, "tracing_on", "0")
		require.NoError(t, os.Remove(instance))
	})
	writeDiskTestFile(t, instance, "tracing_on", "0")
	writeDiskTestFile(t, instance, "trace_clock", "mono")
	writeDiskTestFile(t, instance, "buffer_size_kb", "256")
	for _, event := range []string{"block_rq_issue", "block_rq_requeue", "block_rq_complete"} {
		writeDiskTestFile(t, instance, "events/block/"+event+"/enable", "1")
	}
	if batch {
		writeDiskTestFile(t, instance, "set_ftrace_filter", "blk_mq_end_request_batch")
		writeDiskTestFile(t, instance, "current_tracer", "function")
	}
	writeDiskTestFile(t, instance, "tracing_on", "1")
	return instance
}

func writeDiskTestFile(t *testing.T, dir, file, value string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(value+"\n"), 0600))
}

func diskTraceDurations(t *testing.T, trace string, device disk.Device) ([]time.Duration, int, int) {
	t.Helper()
	// Reads are serial and the devices are idle. Count all completed sectors across
	// partial completions, ignoring reissues when finding the first timestamp.
	event := regexp.MustCompile(fmt.Sprintf(
		`([\d.]+): block_rq_(issue|requeue|complete): %d,%d R\S* .* ([0-9]+) \+ ([0-9]+) `, device.Major, device.Minor))
	var durations []time.Duration
	var start float64
	var active bool
	var remaining, requeues, issues int
	for _, match := range event.FindAllStringSubmatch(trace, -1) {
		seconds, err := strconv.ParseFloat(match[1], 64)
		require.NoError(t, err)
		sectors, err := strconv.Atoi(match[4])
		require.NoError(t, err)
		switch match[2] {
		case "issue":
			issues++
			if !active {
				require.Equal(t, diskReadSize/512, sectors)
				start, remaining, active = seconds, sectors, true
			}
			require.Equal(t, remaining, sectors)
		case "requeue":
			require.True(t, active)
			requeues++
		case "complete":
			require.True(t, active)
			require.LessOrEqual(t, sectors, remaining)
			remaining -= sectors
			if remaining == 0 {
				durations = append(durations, time.Duration((seconds-start)*float64(time.Second)))
				active = false
			}
		}
	}
	require.False(t, active, "%s", trace)
	return durations, requeues, issues
}

func checkDiskTiming(t *testing.T, before, after disk.Snapshot, durations []time.Duration) {
	t.Helper()
	require.Equal(t, before.Dropped, after.Dropped)
	// Allow for text trace precision and time between the BPF and ftrace callbacks.
	const tolerance = 100 * time.Microsecond
	var sum time.Duration
	for _, duration := range durations {
		sum += duration
	}
	require.GreaterOrEqual(t, after.SumNanoseconds, before.SumNanoseconds)
	require.InDelta(t, sum.Nanoseconds(), after.SumNanoseconds-before.SumNanoseconds, float64(tolerance)*float64(len(durations)))
	var seen uint64
	for i, val := range after.Buckets {
		require.GreaterOrEqual(t, val, before.Buckets[i])
		seen += val - before.Buckets[i]
		if i == len(after.Buckets)-1 {
			break
		}
		limit := (2 * time.Microsecond) << i
		var lower, upper uint64
		for _, duration := range durations {
			if duration <= limit-tolerance {
				lower++
			}
			if duration <= limit+tolerance {
				upper++
			}
		}
		require.GreaterOrEqual(t, seen, lower, "bound %s", limit)
		require.LessOrEqual(t, seen, upper, "bound %s", limit)
	}
	require.EqualValues(t, len(durations), seen)
}

func TestDiskFlushSequence(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_DISK_FLUSH") != "1" {
		t.Skip("requires a quiet, privileged disposable guest with a configured null-validation device")
	}
	const path = "/dev/null-validation"
	const config = "/sys/kernel/config/nullb/null-validation"
	configured, err := os.ReadFile(filepath.Join(config, "memory_backed"))
	require.NoError(t, err)
	require.Equal(t, "1", strings.TrimSpace(string(configured)), "restrict writes to a memory-backed null_blk fixture")
	fixture := openDiskFixture(t, path)
	sysfs, err := filepath.EvalSymlinks(fixture.sysfs)
	require.NoError(t, err)
	require.Equal(t, "/sys/devices/virtual/block/null-validation", sysfs)
	for attr, expected := range map[string]string{"queue/write_cache": "write back", "queue/fua": "0"} {
		value, readErr := os.ReadFile(filepath.Join(fixture.sysfs, attr))
		require.NoError(t, readErr)
		require.Equal(t, expected, strings.TrimSpace(string(value)), attr)
	}

	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_DIRECT|unix.O_DSYNC|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Close(fd)) })
	var stat unix.Stat_t
	require.NoError(t, unix.Fstat(fd, &stat))
	require.Equal(t, fixture.device.Major, unix.Major(stat.Rdev))
	require.Equal(t, fixture.device.Minor, unix.Minor(stat.Rdev))

	reader, err := disk.Open()
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	baseline, err := reader.Read(fixture.device)
	require.NoError(t, err)

	buffer, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(buffer)) })
	traceDir := startDiskTrace(t, false)
	n, err := unix.Pwrite(fd, buffer, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, len(buffer), n)
	require.NoError(t, unix.Fsync(fd))
	writeDiskTestFile(t, traceDir, "tracing_on", "0")

	trace, err := os.ReadFile(filepath.Join(traceDir, "trace"))
	require.NoError(t, err)
	event := regexp.MustCompile(fmt.Sprintf(
		`([\d.]+): block_rq_(issue|complete): %d,%d (WS|FF) .* ([0-9]+) \+ ([0-9]+) `, fixture.device.Major, fixture.device.Minor))
	var durations []time.Duration
	starts := make(map[string]float64)
	var intermediate, dataCompletions int
	for _, match := range event.FindAllStringSubmatch(string(trace), -1) {
		seconds, timeErr := strconv.ParseFloat(match[1], 64)
		require.NoError(t, timeErr)
		operation := match[3]
		start, issued := starts[operation]
		if match[2] == "issue" {
			require.False(t, issued, "%s", trace)
			starts[operation] = seconds
			continue
		}
		if operation == "WS" {
			if match[4] == "0" {
				require.False(t, issued, "standalone flush's original request was never issued")
				continue
			}
			require.Equal(t, "2048", match[4])
			require.True(t, issued)
			if match[5] == "8" {
				intermediate++
				continue
			}
			require.Equal(t, "0", match[5])
			dataCompletions++
		}
		require.True(t, issued, "%s", trace)
		durations = append(durations, time.Duration((seconds-start)*float64(time.Second)))
		delete(starts, operation)
	}
	require.Empty(t, starts, "%s", trace)
	require.Equal(t, 1, intermediate, "%s", trace)
	require.Equal(t, 1, dataCompletions, "%s", trace)
	require.GreaterOrEqual(t, len(durations), 3, "expect the data request, postflush, and explicit fsync")
	after, err := reader.Read(fixture.device)
	require.NoError(t, err)
	checkDiskTiming(t, baseline, after, durations)
	t.Logf("%d:%d one full intermediate completion and %d issued requests oracle=%v",
		fixture.device.Major, fixture.device.Minor, len(durations), durations)
}

func TestDiskMultipath(t *testing.T) {
	paths := filepath.SplitList(os.Getenv("NETDATA_EBPF_TEST_DISK_MULTIPATH"))
	if len(paths) == 0 {
		t.Skip("requires a quiet, privileged disposable guest with a request-based multipath device and its backing device")
	}
	require.Len(t, paths, 2, "supply the request-based multipath device first and its sole backing device second")
	upper, lower := openDiskFixture(t, paths[0]), openDiskFixture(t, paths[1])
	require.NotEqual(t, upper.device, lower.device)
	require.DirExists(t, filepath.Join(upper.sysfs, "dm"))
	require.DirExists(t, filepath.Join(upper.sysfs, "mq"), "use request-based multipath")
	backing, err := os.ReadDir(filepath.Join(upper.sysfs, "slaves"))
	require.NoError(t, err)
	require.Len(t, backing, 1)
	backingDev, err := os.ReadFile(filepath.Join(upper.sysfs, "slaves", backing[0].Name(), "dev"))
	require.NoError(t, err)
	require.Equal(t, fmt.Sprintf("%d:%d", lower.device.Major, lower.device.Minor), strings.TrimSpace(string(backingDev)))

	reader, err := disk.Open()
	require.NoError(t, err)
	t.Cleanup(reader.Close)
	beforeUpper, err := reader.Read(upper.device)
	require.NoError(t, err)
	beforeLower, err := reader.Read(lower.device)
	require.NoError(t, err)

	buffer, err := unix.Mmap(-1, 0, diskReadSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, unix.Munmap(buffer)) })
	traceDir := startDiskTrace(t, false)
	n, err := unix.Pread(upper.fd, buffer, 1024*1024)
	require.NoError(t, err)
	require.Equal(t, len(buffer), n)
	// The cloned bio can wake the reader after moving all 128 sectors.
	// Keep tracing until device-mapper also ends the original request.
	event := regexp.MustCompile(fmt.Sprintf(
		`([\d.]+): block_rq_(issue|complete): %d,%d R\S* .* 2048 \+ ([0-9]+) `, upper.device.Major, upper.device.Minor))
	tracePath := filepath.Join(traceDir, "trace")
	require.Eventually(t, func() bool {
		raw, readErr := os.ReadFile(tracePath)
		return readErr == nil && len(event.FindAllSubmatch(raw, 3)) == 3
	}, time.Second, time.Millisecond, "wait for the original request's final completion")
	writeDiskTestFile(t, traceDir, "tracing_on", "0")
	trace, err := os.ReadFile(tracePath)
	require.NoError(t, err)
	events := event.FindAllStringSubmatch(string(trace), -1)
	require.Len(t, events, 3, "%s", trace)
	require.Equal(t, []string{"issue", "128"}, events[0][2:], "%s", trace)
	require.Equal(t, []string{"complete", "128"}, events[1][2:], "%s", trace)
	require.Equal(t, []string{"complete", "0"}, events[2][2:], "%s", trace)
	issued, err := strconv.ParseFloat(events[0][1], 64)
	require.NoError(t, err)
	full, err := strconv.ParseFloat(events[1][1], 64)
	require.NoError(t, err)
	finished, err := strconv.ParseFloat(events[2][1], 64)
	require.NoError(t, err)
	allBytesDuration := time.Duration((full - issued) * float64(time.Second))
	upperDuration := time.Duration((finished - issued) * float64(time.Second))

	lowerDurations, lowerRequeues, lowerIssues := diskTraceDurations(t, string(trace), lower.device)
	require.Len(t, lowerDurations, 1, "%s", trace)
	require.Equal(t, 1, lowerIssues, "%s", trace)
	require.Zero(t, lowerRequeues, "%s", trace)

	afterUpper, err := reader.Read(upper.device)
	require.NoError(t, err)
	afterLower, err := reader.Read(lower.device)
	require.NoError(t, err)
	measured := time.Duration(afterUpper.SumNanoseconds - beforeUpper.SumNanoseconds)
	t.Logf("%d:%d all bytes at %s, final at %s, probe sum delta %s, dropped delta %d",
		upper.device.Major, upper.device.Minor, allBytesDuration, upperDuration, measured, afterUpper.Dropped-beforeUpper.Dropped)
	checkDiskTiming(t, beforeUpper, afterUpper, []time.Duration{upperDuration})
	// The two events can fall in the same bucket and within the general timing tolerance.
	gap := upperDuration - allBytesDuration
	require.Greater(t, gap, 2*time.Microsecond, "the fixture must separate the events beyond ftrace timestamp precision")
	require.Less(t, (measured - upperDuration).Abs(), gap/2, "the upper histogram must resolve the final completion")
	checkDiskTiming(t, beforeLower, afterLower, lowerDurations)
}
