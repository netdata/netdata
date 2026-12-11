// SPDX-License-Identifier: GPL-3.0-or-later

package mount

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/syscalls"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestMount(t *testing.T) {
	t.Run("configuration", func(t *testing.T) {
		reg := collectorapi.Registry{}
		Register(reg)
		creator, ok := reg.Lookup("mount")
		require.True(t, ok)
		assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
		assert.Equal(t, 10, creator.UpdateEvery)
		assert.True(t, creator.Disabled)

		c := creator.CreateV2().(*Collector)
		assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
		collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
		collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
		require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote-node\n"), c),
			"collects only from the local host")
	})

	t.Run("managed job", func(t *testing.T) {
		reader := ebpftest.NewReader[syscalls.Snapshot](t.Context())
		c := New()
		c.open = func() (syscalls.Reader, error) {
			t.Error("preflight attached mount probes")
			return nil, errors.New("unexpected mount probe attachment")
		}
		job := ebpftest.NewJob[syscalls.Snapshot](t, "mount", c, c.UpdateEvery)
		acquiring, acquired := make(chan struct{}), make(chan struct{})
		c.open = func() (syscalls.Reader, error) {
			return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
		}
		job.Start()
		ebpftest.Receive(t, acquiring)
		select {
		case <-job.Run.StartupDone():
			t.Fatal("job became ready before it attached mount probes")
		default:
		}
		assert.Empty(t, job.Output)
		close(acquired)
		ebpftest.Receive(t, job.Run.StartupDone())
		require.NoError(t, job.Run.StartupErr())

		wire := job.Collect(reader, ebpftest.ReadResult[syscalls.Snapshot]{
			Snapshot: syscalls.Snapshot{
				"mount":  {Calls: 21, Errors: 2},
				"umount": {Calls: 15, Errors: 0},
			},
		})
		// The shipped eBPF mount charts are the oracle for contexts, units,
		// family, ordering, and dimensions. Chart IDs are framework-owned.
		calls := assertMountChart(t, wire, "mount_points.call", 2190)
		failed := assertMountChart(t, wire, "mount_points.error", 2191)
		assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'mount' = 21\nSET 'umount' = 15\nEND ", calls))
		assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'mount' = 2\nSET 'umount' = 0\nEND ", failed))
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

		wire = job.Collect(reader, ebpftest.ReadResult[syscalls.Snapshot]{
			Snapshot: syscalls.Snapshot{"mount": {Calls: 24}},
			Err:      errors.New("map read failed"),
		})
		assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", calls))
		assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", failed))
		assert.Contains(t, wire, "SET 'failed' = 1")

		wire = job.Collect(reader, ebpftest.ReadResult[syscalls.Snapshot]{
			Snapshot: syscalls.Snapshot{
				"mount":  {Calls: 1, Errors: 0},
				"umount": {Calls: 7, Errors: 1},
			},
		})
		assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'mount' = 1\nSET 'umount' = 7\nEND ", calls))
		assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'mount' = 0\nSET 'umount' = 1\nEND ", failed))

		job.BeginCollection(reader)
		job.Run.Stop(nil)
		assert.Zero(t, reader.CloseCount())
		reader.Respond(ebpftest.ReadResult[syscalls.Snapshot]{})
		ebpftest.Receive(t, job.Done)
		assert.Nil(t, job.Run.Failure())
		wire = ebpftest.Receive(t, job.Output)
		assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", calls))
		assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", failed))
		job.Cleanup()
		c.Cleanup(t.Context())
		assert.EqualValues(t, 1, reader.CloseCount())
	})

	t.Run("canceled attachment", func(t *testing.T) {
		reader := ebpftest.NewReader[syscalls.Snapshot](t.Context())
		c := New()
		acquiring, acquired := make(chan struct{}), make(chan struct{})
		c.open = func() (syscalls.Reader, error) {
			return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
		}
		job := ebpftest.NewJob[syscalls.Snapshot](t, "mount", c, c.UpdateEvery)
		job.Start()
		ebpftest.Receive(t, acquiring)
		job.Run.Stop(nil)
		close(acquired)
		ebpftest.Receive(t, job.Done)

		require.ErrorIs(t, job.Run.StartupErr(), context.Canceled)
		assert.Nil(t, job.Run.Failure())
		job.Cleanup()
		assert.EqualValues(t, 1, reader.CloseCount())
		assert.Empty(t, job.Output)
	})
}

func assertMountChart(t *testing.T, wire, context string, priority int) string {
	t.Helper()
	header := regexp.MustCompile(fmt.Sprintf(
		`(?m)^CHART '([^']+)' '' '[^']+' 'calls/s' 'mount \(eBPF\)' '%s' 'line' '%d' '10'[^\n]*\n(?:CLABEL[^\n]*\n)*(?:DIMENSION[^\n]*\n)+`,
		regexp.QuoteMeta(context), priority,
	))
	match := header.FindStringSubmatch(wire)
	require.Len(t, match, 2, "missing chart %s in %s", context, wire)
	dimensions := regexp.MustCompile(`(?m)^DIMENSION [^\n]*$`).FindAllString(match[0], -1)
	assert.ElementsMatch(t, []string{
		"DIMENSION 'mount' 'mount' 'incremental' '1' '1' 'type=int'",
		"DIMENSION 'umount' 'umount' 'incremental' '1' '1' 'type=int'",
	}, dimensions)
	return match[1]
}
