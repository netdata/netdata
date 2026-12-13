// SPDX-License-Identifier: GPL-3.0-or-later

package irq

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	irqprobe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/irq"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestIRQConfiguration(t *testing.T) {
	registry := collectorapi.Registry{}
	Register(registry)
	for _, name := range []string{"softirq", "hardirq"} {
		t.Run(name, func(t *testing.T) {
			creator, ok := registry.Lookup(name)
			require.True(t, ok)
			assert.True(t, creator.Disabled)
			assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
			assert.Equal(t, 10, creator.UpdateEvery)
			c := creator.CreateV2().(*Collector)
			assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
			collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
			collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
			require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote-node\n"), c), "collects only from the local host")
		})
	}
}

func TestSoftIRQManaged(t *testing.T) {
	reader := ebpftest.NewReader[irqprobe.Snapshot](t.Context())
	c := newCollector("softirq", softCharts, func() (irqprobe.Reader, error) { return reader, nil })
	job := ebpftest.NewJob[irqprobe.Snapshot](t, "softirq", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	totals := map[string]uint64{
		"HI": 0, "TIMER": 0, "NET_TX": 0, "NET_RX": 40000000, "BLOCK": 0,
		"IRQ_POLL": 0, "TASKLET": 0, "SCHED": 0, "HRTIMER": 0, "RCU": 0,
	}
	result := ebpftest.ReadResult[irqprobe.Snapshot]{Snapshot: irqprobe.Snapshot{Vectors: totals}}
	wire := job.Collect(reader, result)
	assert.Contains(t, wire, "'milliseconds/s' 'softirqs' 'system.softirq_time' 'stacked'")
	for name, value := range totals {
		assert.Contains(t, wire, fmt.Sprintf("DIMENSION '%s' '%s' 'incremental' '1' '1000000' 'type=float'", name, name))
		assert.Contains(t, wire, fmt.Sprintf("SET '%s' = %d\n", name, value))
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	result.Err = errors.New("incomplete per-CPU read")
	wire = job.Collect(reader, result)
	assert.Contains(t, wire, "SET 'failed' = 1")
	assert.NotContains(t, wire, "SET 'NET_RX'")

	job.BeginCollection(reader)
	job.Run.Stop(nil)
	assert.Zero(t, reader.CloseCount())
	reader.Respond(ebpftest.ReadResult[irqprobe.Snapshot]{Snapshot: result.Snapshot})
	ebpftest.Receive(t, job.Done)
	assert.NotContains(t, ebpftest.Receive(t, job.Output), "SET 'NET_RX'")
	job.Cleanup()
	c.Cleanup(t.Context())
	assert.EqualValues(t, 1, reader.CloseCount())
}

func TestCanceledIRQAttachment(t *testing.T) {
	reader := ebpftest.NewReader[irqprobe.Snapshot](t.Context())
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c := newCollector("softirq", softCharts, func() (irqprobe.Reader, error) {
		return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
	})
	job := ebpftest.NewJob[irqprobe.Snapshot](t, "softirq", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, acquiring)
	job.Run.Stop(nil)
	close(acquired)
	ebpftest.Receive(t, job.Done)
	require.ErrorIs(t, job.Run.StartupErr(), context.Canceled)
	job.Cleanup()
	assert.EqualValues(t, 1, reader.CloseCount())
	assert.Empty(t, job.Output)
}

type hardTestReader struct {
	*ebpftest.Reader[irqprobe.Snapshot]
	pruned []uint32
}

func (r *hardTestReader) PruneDevices(irqs []uint32) error {
	r.pruned = append(r.pruned, irqs...)
	return nil
}

func TestHardIRQManaged(t *testing.T) {
	reader := &hardTestReader{Reader: ebpftest.NewReader[irqprobe.Snapshot](t.Context())}
	c := newCollector("hardirq", hardCharts, func() (irqprobe.Reader, error) { return reader, nil })
	dir := t.TempDir()
	c.devices.path = filepath.Join(dir, "interrupts")
	c.devices.sysfsPath = filepath.Join(dir, "irq")
	irqDir := filepath.Join(c.devices.sysfsPath, "21")
	require.NoError(t, os.MkdirAll(irqDir, 0700))
	actions := filepath.Join(irqDir, "actions")
	require.NoError(t, os.WriteFile(actions, []byte("virtio0,virtio1\n"), 0600))
	job := ebpftest.NewJob[irqprobe.Snapshot](t, "hardirq", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	result := ebpftest.ReadResult[irqprobe.Snapshot]{Snapshot: irqprobe.Snapshot{
		Vectors: map[string]uint64{"local_timer": 1000000},
		Devices: map[uint32]uint64{21: 3000000},
	}}
	require.NoError(t, os.WriteFile(c.devices.path, []byte(" CPU0\n 21: "), 0600))
	wire := job.Collect(reader.Reader, result)
	assert.Contains(t, wire, "SET 'failed' = 1")
	assert.NotContains(t, wire, "'system.hardirq_time'")
	assert.Empty(t, reader.pruned)

	require.NoError(t, os.WriteFile(c.devices.path, []byte(" CPU0\n 21: 18 IO-APIC 21-fasteoi virtio0, virtio1\n"), 0600))
	wire = job.Collect(reader.Reader, result)
	chartDefs := regexp.MustCompile(`(?m)^CHART '([^']+)' [^\n]*'milliseconds/s' 'interrupts' 'system\.hardirq_time' 'line' [^\n]*\n(?:CLABEL[^\n]*\n|DIMENSION[^\n]*\n)*`)
	defs := chartDefs.FindAllStringSubmatch(wire, -1)
	require.Len(t, defs, 2, wire)
	var deviceChart string
	for _, def := range defs {
		assert.Equal(t, 1, strings.Count(def[0], "DIMENSION "))
		assert.Contains(t, def[0], "DIMENSION 'time' 'time' 'incremental' '1' '1000000' 'type=float'")
		if strings.Contains(def[0], "CLABEL 'irq' '21'") {
			deviceChart = def[1]
			assert.Contains(t, def[0], "CLABEL 'handlers' 'virtio0 + virtio1'")
		} else {
			assert.Contains(t, def[0], "CLABEL 'irq' 'local_timer'")
			assert.NotContains(t, def[0], "CLABEL 'handlers'")
		}
	}
	require.NotEmpty(t, deviceChart)
	assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'time' = 0\n", deviceChart))
	result.Snapshot.Devices[21] += 4000000
	wire = job.Collect(reader.Reader, result)
	assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'time' = 4000000\n", deviceChart))

	require.NoError(t, os.WriteFile(actions, []byte("virtio1\n"), 0600))
	require.NoError(t, os.WriteFile(c.devices.path, []byte(" CPU0\n 21: 24 IO-APIC 21-fasteoi virtio1\n"), 0600))
	result.Snapshot.Devices[21] += 3000000
	wire = job.Collect(reader.Reader, result)
	assert.Contains(t, wire, "CLABEL 'handlers' 'virtio1'")
	assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'time' = 0\n", deviceChart))
	assert.Empty(t, reader.pruned)

	require.NoError(t, os.WriteFile(c.devices.path, []byte(" CPU0\n"), 0600))
	require.NoError(t, os.Rename(irqDir, irqDir+".retired"))
	wire = job.Collect(reader.Reader, result)
	assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", deviceChart))
	assert.Equal(t, []uint32{21}, reader.pruned)
	job.Cleanup()
	assert.EqualValues(t, 1, reader.CloseCount())
}
