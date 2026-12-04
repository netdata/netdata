// SPDX-License-Identifier: GPL-3.0-or-later

package sync

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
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
	t.Run("alert targets the sync syscall instance", func(t *testing.T) {
		health, err := os.ReadFile("../../config/health.d/ebpf-dev-sync.conf")
		require.NoError(t, err)
		collecttest.AssertHealthAlertsTargetChartTemplate(t, health, chartTemplate)
		alerts := collecttest.ParseHealthAlerts(health)
		require.Len(t, alerts, 1)
		assert.Equal(t, "system_sync_frequency", alerts[0].Name)
		assert.Equal(t, "sum -1m of calls", alerts[0].Lookup)
		assert.Regexp(t, `(?m)^chart labels:\s*syscall=sync\s*$`, string(health))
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
		collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
		collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
		require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote-node\n"), c),
			"collects only from the local host")
	})

	for name, tc := range map[string]struct {
		snapshot    syscalls.Snapshot
		unavailable string
	}{
		"all calls": {
			snapshot: syscalls.Snapshot{
				"sync": {Calls: 0}, "syncfs": {Calls: 12}, "msync": {Calls: 13},
				"fsync": {Calls: 14}, "fdatasync": {Calls: 15}, "sync_file_range": {Calls: 16},
			},
		},
		"missing kernel hooks": {
			snapshot:    syscalls.Snapshot{"syncfs": {Calls: 31}, "fsync": {Calls: 32}},
			unavailable: "synchronization probes unavailable on this kernel: sync, msync, fdatasync, sync_file_range",
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader := ebpftest.NewReader[syscalls.Snapshot](t.Context())
			c := New()
			// Old development files may still contain this removed field.
			require.NoError(t, yaml.Unmarshal([]byte("syscalls: [sync]\n"), c))
			c.open = func() (syscalls.Reader, error) {
				t.Fatal("preflight attached synchronization probes")
				return nil, nil
			}
			job := ebpftest.NewJob[syscalls.Snapshot](t, "sync", c, c.UpdateEvery)
			var logs bytes.Buffer
			c.Logger = logger.NewWithWriter(&logs)
			c.open = func() (syscalls.Reader, error) { return reader, nil }
			job.Start()
			ebpftest.Receive(t, job.Run.StartupDone())
			require.NoError(t, job.Run.StartupErr())

			wire := job.Collect(reader, ebpftest.ReadResult[syscalls.Snapshot]{Snapshot: tc.snapshot})
			definition := regexp.MustCompile(`(?m)^CHART '([^']+)' [^\n]*'calls/s' 'synchronization \(eBPF\)' 'system\.sync_calls' 'line' [^\n]*\n(?:CLABEL[^\n]*\n|DIMENSION[^\n]*\n)*`)
			label := regexp.MustCompile(`(?m)^CLABEL 'syscall' '([^']+)'`)
			defs := definition.FindAllStringSubmatch(wire, -1)
			require.Len(t, defs, len(tc.snapshot), wire)
			var observed []string
			for _, def := range defs {
				match := label.FindStringSubmatch(def[0])
				require.Len(t, match, 2, def[0])
				syscall := match[1]
				counter, ok := tc.snapshot[syscall]
				require.True(t, ok, "unexpected syscall label %q", syscall)
				observed = append(observed, syscall)
				assert.Equal(t, 1, strings.Count(def[0], "DIMENSION "))
				assert.Contains(t, def[0], "DIMENSION 'calls' 'calls' 'incremental' '1' '1'")
				assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'calls' = %d\n", def[1], counter.Calls))
			}
			assert.ElementsMatch(t, slices.Collect(maps.Keys(tc.snapshot)), observed)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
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
		attachErr := errors.New("no supported synchronization syscall found")
		c.open = func() (syscalls.Reader, error) { return nil, attachErr }
		job := ebpftest.NewJob[syscalls.Snapshot](t, "sync", c, c.UpdateEvery)
		job.Start()
		ebpftest.Receive(t, job.Done)

		require.ErrorIs(t, job.Run.StartupErr(), attachErr)
		require.ErrorContains(t, job.Run.StartupErr(), "attach synchronization probes")
		require.NotNil(t, job.Run.Failure())
		assert.False(t, job.Run.Failure().AfterReady())
		assert.Empty(t, job.Output)
	})
}
