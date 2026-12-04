// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/irq"
)

const (
	irqDiskEnv = "NETDATA_EBPF_TEST_IRQ_DISK"
	irqNameEnv = "NETDATA_EBPF_TEST_IRQ_NAME"
	irqPackets = 512
)

var irqVectorEvents = map[string]string{
	"apic_thermal":        "thermal_apic",
	"apic_threshold":      "threshold_apic",
	"apic_error":          "error_apic",
	"apic_deferred_error": "deferred_error_apic",
	"apic_spurious":       "spurious_apic",
	"func_call":           "call_function",
	"func_call_single":    "call_function_single",
	"reschedule":          "reschedule",
	"local_timer":         "local_timer",
	"irq_work":            "irq_work",
	"x86_platform_ipi":    "x86_platform_ipi",
}

func TestIRQTiming(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_IRQ") != "1" {
		t.Skip("requires a quiet, privileged disposable two-CPU guest with tracefs and a scratch block device")
	}
	device := os.Getenv(irqDiskEnv)
	name := os.Getenv(irqNameEnv)
	require.NotEmpty(t, device, irqDiskEnv)
	require.NotEmpty(t, name, irqNameEnv)
	number := namedIRQ(t, name)

	soft, err := irq.OpenSoftIRQ()
	require.NoError(t, err)
	defer soft.Close()
	hard, err := irq.OpenHardIRQ()
	require.NoError(t, err)
	defer hard.Close()

	// Record real tracepoint entry/exit timestamps in a private ftrace instance.
	// Raw text preserves nanoseconds. Each filtered pair has its own event IDs,
	// so there is no need to parse architecture-specific payload layouts.
	const tracefs = "/sys/kernel/tracing"
	instance := filepath.Join(tracefs, "instances", fmt.Sprintf("netdata-irq-%d", os.Getpid()))
	require.NoError(t, os.Mkdir(instance, 0700))
	t.Cleanup(func() { require.NoError(t, os.Remove(instance)) })
	writeIRQTrace(t, instance, "tracing_on", "0")
	writeIRQTrace(t, instance, "trace_clock", "mono")
	writeIRQTrace(t, instance, "options/raw", "1")
	writeIRQTrace(t, instance, "buffer_size_kb", "1024")

	netRX := &irqTracePair{name: "NET_RX"}
	disk := &irqTracePair{name: name}
	attachIRQTrace(t, instance, netRX, "irq/softirq", "vec==3")
	attachIRQTrace(t, instance, disk, "irq/irq_handler", fmt.Sprintf("irq==%d", number))
	pairs := []*irqTracePair{netRX, disk}
	timer := &irqTracePair{name: "local_timer"}
	var wantHardwareVectors []string
	if runtime.GOARCH == "amd64" {
		for name, event := range irqVectorEvents {
			event = "irq_vectors/" + event
			_, entryErr := os.Stat(filepath.Join(instance, "events", event+"_entry", "id"))
			_, exitErr := os.Stat(filepath.Join(instance, "events", event+"_exit", "id"))
			if entryErr != nil || exitErr != nil {
				continue
			}
			wantHardwareVectors = append(wantHardwareVectors, name)
			if name == timer.name {
				attachIRQTrace(t, instance, timer, event, "")
				pairs = append(pairs, timer)
			}
		}
	}

	beforeSoft, err := soft.Read()
	require.NoError(t, err)
	beforeHard, err := hard.Read()
	require.NoError(t, err)
	checkIRQNames(t, beforeSoft.Vectors, []string{
		"HI", "TIMER", "NET_TX", "NET_RX", "BLOCK", "IRQ_POLL", "TASKLET", "SCHED", "HRTIMER", "RCU",
	})
	checkIRQNames(t, beforeHard.Vectors, wantHardwareVectors)
	require.Empty(t, beforeSoft.Devices)

	writeIRQTrace(t, instance, "tracing_on", "1")
	runIRQWorkload(t, device)
	writeIRQTrace(t, instance, "tracing_on", "0")
	afterSoft, err := soft.Read()
	require.NoError(t, err)
	afterHard, err := hard.Read()
	require.NoError(t, err)
	require.Zero(t, afterHard.DroppedDeviceSamples)
	readIRQTrace(t, instance, pairs)

	require.GreaterOrEqual(t, netRX.count, irqPackets)
	require.Len(t, netRX.cpus, 2, "loopback handlers ran on both workload CPUs")
	require.GreaterOrEqual(t, disk.count, 128, "the named IRQ handled real disk completions")
	netRX.compare(t, beforeSoft.Vectors[netRX.name], afterSoft.Vectors[netRX.name])
	disk.compare(t, beforeHard.Devices[number], afterHard.Devices[number])
	if timer.entry != 0 {
		require.GreaterOrEqual(t, timer.count, 4)
		timer.compare(t, beforeHard.Vectors[timer.name], afterHard.Vectors[timer.name])
	}

	require.NoError(t, hard.PruneDevices([]uint32{number, number}))
	pruned, err := hard.Read()
	require.NoError(t, err)
	// Another device sharing the IRQ can already have recreated its counter.
	baseline := pruned.Devices[number]
	runIRQWorkload(t, device)
	reopened, err := hard.Read()
	require.NoError(t, err)
	require.Greater(t, reopened.Devices[number], baseline)
}

// TestIRQWorkload can also run against an installed Agent.
func TestIRQWorkload(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_IRQ_WORKLOAD") != "1" {
		t.Skip("requires selecting the IRQ workload on a disposable two-CPU guest")
	}
	device := os.Getenv(irqDiskEnv)
	require.NotEmpty(t, device, irqDiskEnv)
	runIRQWorkload(t, device)
}

func runIRQWorkload(t *testing.T, device string) {
	t.Helper()
	var available unix.CPUSet
	require.NoError(t, unix.SchedGetaffinity(0, &available))
	require.True(t, available.Count() == 2 && available.IsSet(0) && available.IsSet(1), "use a guest with CPUs 0 and 1")
	t.Run("workload", func(t *testing.T) {
		for cpu := range 2 {
			t.Run(fmt.Sprintf("cpu%d", cpu), func(t *testing.T) {
				t.Parallel()
				runtime.LockOSThread()
				defer runtime.UnlockOSThread()
				var original, selected unix.CPUSet
				require.NoError(t, unix.SchedGetaffinity(0, &original))
				selected.Set(cpu)
				require.NoError(t, unix.SchedSetaffinity(0, &selected))
				defer func() { require.NoError(t, unix.SchedSetaffinity(0, &original)) }()
				runIRQPackets(t)
				runIRQDirectReads(t, device)
			})
		}
	})
}

func runIRQPackets(t *testing.T) {
	t.Helper()
	dst, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer dst.Close()
	src, err := net.DialUDP("udp4", nil, dst.LocalAddr().(*net.UDPAddr))
	require.NoError(t, err)
	defer src.Close()
	require.NoError(t, dst.SetReadDeadline(time.Now().Add(15*time.Second)))
	payload := []byte{1, 2, 3, 4}
	buf := make([]byte, len(payload))
	for range irqPackets {
		n, err := src.Write(payload)
		require.NoError(t, err)
		require.Equal(t, len(payload), n)
		n, err = dst.Read(buf)
		require.NoError(t, err)
		require.Equal(t, payload, buf[:n])
	}
}

func runIRQDirectReads(t *testing.T, device string) {
	t.Helper()
	fd, err := unix.Open(device, unix.O_RDONLY|unix.O_DIRECT|unix.O_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(fd)
	buf, err := unix.Mmap(-1, 0, 4096, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANONYMOUS)
	require.NoError(t, err)
	defer unix.Munmap(buf)
	for block := range 256 {
		n, err := unix.Pread(fd, buf, int64(block*len(buf)))
		require.NoError(t, err)
		require.Equal(t, len(buf), n)
	}
}

func namedIRQ(t *testing.T, name string) uint32 {
	t.Helper()
	data, err := os.ReadFile("/proc/interrupts")
	require.NoError(t, err)
	for _, line := range strings.Split(string(data), "\n") {
		number, status, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		irqNames := strings.Fields(status)
		for _, action := range strings.Split(strings.Join(irqNames, " "), ",") {
			if !strings.HasSuffix(" "+strings.TrimSpace(action), " "+name) {
				continue
			}
			value, err := strconv.ParseUint(strings.TrimSpace(number), 10, 32)
			require.NoError(t, err)
			return uint32(value)
		}
	}
	t.Fatalf("no numeric IRQ has action %q in /proc/interrupts", name)
	return 0
}

type irqTracePair struct {
	name        string
	entry, exit uint64
	count       int
	ns          uint64
	cpus        map[uint64]bool
}

func (p *irqTracePair) compare(t *testing.T, before, after uint64) {
	t.Helper()
	require.GreaterOrEqual(t, after, before, p.name)
	require.Positive(t, p.ns, p.name)
	delta := after - before
	t.Logf("%s: BPF=%d ns ftrace=%d ns pairs=%d CPUs=%d", p.name, delta, p.ns, p.count, len(p.cpus))
	// The callbacks timestamp at different points in the hook, and the BPF
	// reads bracket the trace window. Allow for the measured difference on
	// emulated arm64, where the extra callback is relatively expensive.
	assert.InDelta(t, p.ns, delta, float64(p.ns)*0.35, p.name)
}

func attachIRQTrace(t *testing.T, instance string, pair *irqTracePair, event, filter string) {
	t.Helper()
	for suffix, id := range map[string]*uint64{"_entry": &pair.entry, "_exit": &pair.exit} {
		dir := filepath.Join("events", event+suffix)
		*id = irqTraceUint(t, readIRQTraceFile(t, instance, filepath.Join(dir, "id")))
		if filter != "" {
			writeIRQTrace(t, instance, filepath.Join(dir, "filter"), filter)
		}
		writeIRQTrace(t, instance, filepath.Join(dir, "enable"), "1")
	}
}

func readIRQTrace(t *testing.T, instance string, pairs []*irqTracePair) {
	t.Helper()
	stats, err := filepath.Glob(filepath.Join(instance, "per_cpu", "cpu*", "stats"))
	require.NoError(t, err)
	require.NotEmpty(t, stats)
	for _, path := range stats {
		for _, line := range strings.Split(readIRQTraceFile(t, instance, path[len(instance)+1:]), "\n") {
			field, value, _ := strings.Cut(line, ":")
			switch field {
			case "overrun", "commit overrun", "dropped events":
				require.Zero(t, irqTraceUint(t, value), "%s %s", path, field)
			}
		}
	}

	type interval struct {
		pair *irqTracePair
		cpu  uint64
	}
	starts := make(map[interval]uint64)
	events := make(map[uint64]*irqTracePair)
	for _, p := range pairs {
		events[p.entry], events[p.exit] = p, p
		p.cpus = make(map[uint64]bool)
	}
	file, err := os.Open(filepath.Join(instance, "trace"))
	require.NoError(t, err)
	defer file.Close()
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		require.GreaterOrEqual(t, len(fields), 5, line)
		require.Equal(t, "type:", fields[3], line)
		cpu, now, id := irqTraceUint(t, fields[1]), irqTraceUint(t, fields[2]), irqTraceUint(t, fields[4])
		p := events[id]
		require.NotNil(t, p, line)
		key := interval{p, cpu}
		if id == p.entry {
			require.Zero(t, starts[key], "unpaired %s entry on CPU %d", p.name, cpu)
			starts[key] = now
		} else if start, found := starts[key]; found {
			require.GreaterOrEqual(t, now, start, line)
			p.ns += now - start
			p.count++
			p.cpus[cpu] = true
			delete(starts, key)
		}
		// An entry or exit may straddle a tracing boundary.
	}
	require.NoError(t, scanner.Err())
}

func readIRQTraceFile(t *testing.T, instance, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(instance, path))
	require.NoError(t, err)
	return string(data)
}

func writeIRQTrace(t *testing.T, instance, path, value string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(instance, path), []byte(value), 0600))
}

func irqTraceUint(t *testing.T, value string) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	require.NoError(t, err, value)
	return n
}

func checkIRQNames(t *testing.T, values map[string]uint64, want []string) {
	t.Helper()
	var got []string
	for name := range values {
		got = append(got, name)
	}
	require.ElementsMatch(t, want, got)
}
