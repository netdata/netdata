// SPDX-License-Identifier: GPL-3.0-or-later

package sync

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/syscalls"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestSync(t *testing.T) {
	t.Run("stock alarm follows the chart context", func(t *testing.T) {
		health, err := os.ReadFile("../../../../../health/health.d/synchronization.conf")
		require.NoError(t, err)
		// An instance rule would target the shipped C chart ID and miss the native chart.
		require.Regexp(t, `(?m)^\s*template:\s*sync_freq\s*$`, string(health))
		collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplate)
	})

	t.Run("configuration", func(t *testing.T) {
		reg := collectorapi.Registry{}
		Register(reg)
		creator, ok := reg.Lookup("sync")
		require.True(t, ok)
		assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
		assert.Equal(t, 10, creator.UpdateEvery)
		assert.True(t, creator.Disabled)

		c := creator.CreateV2().(*Collector)
		all := []string{"sync", "syncfs", "msync", "fsync", "fdatasync", "sync_file_range"}
		require.NoError(t, yaml.Unmarshal([]byte("update_every: 3\n"), c))
		assert.Equal(t, Config{UpdateEvery: 3, Syscalls: all}, c.Configuration())
		collecttest.TestConfigurationSerialize(t, c,
			[]byte(`{"update_every":3,"syscalls":["sync","fsync"]}`),
			[]byte("update_every: 3\nsyscalls: [sync, fsync]\n"),
		)
		collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
		require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote-node\n"), c),
			"collects only from the local host")

		for name, tc := range map[string]struct {
			raw string
			err string
		}{
			"empty":     {"[]", "syscalls must contain at least one syscall"},
			"null":      {"null", "syscalls must contain at least one syscall"},
			"duplicate": {"[sync, sync]", "duplicate syscall"},
			"unknown":   {"[sync, read]", "unsupported syscall at syscalls[1]"},
		} {
			t.Run(name, func(t *testing.T) {
				c := New()
				require.NoError(t, yaml.Unmarshal([]byte("syscalls: "+tc.raw+"\n"), c))
				require.ErrorContains(t, c.Init(t.Context()), tc.err)
			})
		}
	})

	type chart struct {
		priority int
		samples  map[string]uint64
	}
	for name, tc := range map[string]struct {
		selected    []string
		snapshot    syscalls.Snapshot
		charts      map[string]chart
		unavailable string
	}{
		"all selected by default": {
			snapshot: syscalls.Snapshot{
				"sync":            {Calls: 11},
				"syncfs":          {Calls: 12},
				"msync":           {Calls: 13},
				"fsync":           {Calls: 14},
				"fdatasync":       {Calls: 15},
				"sync_file_range": {Calls: 16},
			},
			charts: map[string]chart{
				"mem.file_sync":    {21300, map[string]uint64{"fsync": 14, "fdatasync": 15}},
				"mem.memory_map":   {21301, map[string]uint64{"msync": 13}},
				"mem.sync":         {21302, map[string]uint64{"sync": 11, "syncfs": 12}},
				"mem.file_segment": {21303, map[string]uint64{"sync_file_range": 16}},
			},
		},
		"paired charts with one selected dimension each": {
			selected: []string{"sync", "fdatasync"},
			snapshot: syscalls.Snapshot{"sync": {Calls: 0}, "fdatasync": {Calls: 22}},
			charts: map[string]chart{
				"mem.sync":      {21302, map[string]uint64{"sync": 0}},
				"mem.file_sync": {21300, map[string]uint64{"fdatasync": 22}},
			},
		},
		"paired charts with a requested hook unavailable": {
			selected: []string{"fsync", "syncfs", "fdatasync", "sync_file_range"},
			snapshot: syscalls.Snapshot{"syncfs": {Calls: 31}, "fsync": {Calls: 32}},
			charts: map[string]chart{
				"mem.sync":      {21302, map[string]uint64{"syncfs": 31}},
				"mem.file_sync": {21300, map[string]uint64{"fsync": 32}},
			},
			unavailable: "requested synchronization probes unavailable on this kernel: fdatasync, sync_file_range",
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader := ebpftest.NewReader[syscalls.Snapshot](t.Context())
			c := New()
			selected := tc.selected
			if selected == nil {
				selected = []string{"sync", "syncfs", "msync", "fsync", "fdatasync", "sync_file_range"}
			} else {
				require.NoError(t, yaml.Unmarshal([]byte("syscalls: ["+strings.Join(selected, ", ")+"]\n"), c))
			}
			c.open = func([]string) (syscalls.Reader, error) {
				t.Error("preflight attached synchronization probes")
				return nil, errors.New("unexpected synchronization probe attachment")
			}
			job := ebpftest.NewJob[syscalls.Snapshot](t, "sync", c, c.UpdateEvery)
			var logs bytes.Buffer
			c.Logger = logger.NewWithWriter(&logs)
			c.open = func(names []string) (syscalls.Reader, error) {
				assert.Equal(t, selected, names)
				return reader, nil
			}
			job.Start()
			ebpftest.Receive(t, job.Run.StartupDone())
			require.NoError(t, job.Run.StartupErr())

			wire := job.Collect(reader, ebpftest.ReadResult[syscalls.Snapshot]{Snapshot: tc.snapshot})
			// The shipped eBPF sync charts define the context, family, units,
			// priorities and dimension names. The approved selection determines
			// which of them appear in this first frame.
			header := regexp.MustCompile(`(?m)^CHART '([^']+)' '' '[^']+' 'calls/s' 'synchronization \(eBPF\)' '(mem\.[^']+)' 'line' '([0-9]+)' '10'[^\n]*\n(?:CLABEL[^\n]*\n)*(?:DIMENSION[^\n]*\n)+`)
			matches := header.FindAllStringSubmatch(wire, -1)
			require.Len(t, matches, len(tc.charts), "unexpected charts in %s", wire)
			dimensionLines := regexp.MustCompile(`(?m)^DIMENSION [^\n]*$`)
			for _, match := range matches {
				want, ok := tc.charts[match[2]]
				require.True(t, ok, "unexpected context %s", match[2])
				assert.Equal(t, fmt.Sprint(want.priority), match[3])
				var dimensions, samples []string
				for dim, count := range want.samples {
					dimensions = append(dimensions, fmt.Sprintf("DIMENSION '%[1]s' '%[1]s' 'incremental' '1' '1' 'type=int'", dim))
					samples = append(samples, fmt.Sprintf("SET '%s' = %d", dim, count))
				}
				assert.ElementsMatch(t, dimensions, dimensionLines.FindAllString(match[0], -1))
				_, frame, found := strings.Cut(wire, fmt.Sprintf("BEGIN '%s'\n", match[1]))
				require.True(t, found, "missing samples for %s", match[2])
				frame, _, found = strings.Cut(frame, "END ")
				require.True(t, found, "missing end of samples for %s", match[2])
				assert.ElementsMatch(t, samples, strings.Split(strings.TrimSpace(frame), "\n"))
			}
			if tc.selected == nil {
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
			if tc.unavailable != "" {
				require.Contains(t, logs.String(), tc.unavailable)
				job.Collect(reader, ebpftest.ReadResult[syscalls.Snapshot]{Snapshot: tc.snapshot})
				assert.Equal(t, 1, strings.Count(logs.String(), tc.unavailable))
			}
			job.Cleanup()
			c.Cleanup(t.Context())
			assert.EqualValues(t, 1, reader.CloseCount())
		})
	}

	t.Run("startup failure", func(t *testing.T) {
		c := New()
		c.Syscalls = []string{"syncfs", "fdatasync"}
		attachErr := errors.New("none of the requested synchronization probes attached")
		c.open = func([]string) (syscalls.Reader, error) { return nil, attachErr }
		job := ebpftest.NewJob[syscalls.Snapshot](t, "sync", c, c.UpdateEvery)
		job.Start()
		ebpftest.Receive(t, job.Done)

		require.ErrorIs(t, job.Run.StartupErr(), attachErr)
		require.ErrorContains(t, job.Run.StartupErr(), "attach synchronization probes for syncfs, fdatasync")
		require.NotNil(t, job.Run.Failure())
		assert.False(t, job.Run.Failure().AfterReady())
		assert.Empty(t, job.Output)
	})
}
