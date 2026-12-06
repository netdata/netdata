// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, workload.New())
	creator, ok := reg.Lookup("process")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.Equal(t, 10, creator.UpdateEvery)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)

	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":3,"collect_pids":true,"report_errors":true}`), []byte("update_every: 3\ncollect_pids: true\nreport_errors: true\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	assert.ErrorContains(t, yaml.Unmarshal([]byte("vnode: other\n"), c), "collects only from the local host")
	c.UpdateEvery = 0
	assert.Error(t, c.Init(t.Context()))
}

func TestManagedProcess(t *testing.T) {
	for name, report := range map[string]bool{"default": false, "with failures": true} {
		t.Run(name, func(t *testing.T) {
			c := New(workload.New())
			c.ReportErrors = report
			reader := ebpftest.NewReader[native.Snapshot](t.Context())
			c.open = func(bool) (native.Reader, error) {
				t.Fatal("preflight attached kernel probes")
				return nil, nil
			}
			job := ebpftest.NewJob[native.Snapshot](t, "process", c, c.UpdateEvery)
			c.open = func(reportErrors bool) (native.Reader, error) {
				assert.Equal(t, report, reportErrors)
				return reader, nil
			}
			job.Start()
			ebpftest.Receive(t, job.Run.StartupDone())
			require.NoError(t, job.Run.StartupErr())

			sample := native.Snapshot{Processes: 7, Threads: 11, Exited: 5, Released: 3, Failed: 2}
			wire := job.Collect(reader, ebpftest.ReadResult[native.Snapshot]{Snapshot: sample})
			want := map[string]string{
				"system.process_thread": "SET 'process' = 7\nSET 'thread' = 11\n",
				"system.exit":           "SET 'exited' = 5\nSET 'released' = 3\n",
			}
			if report {
				want["system.task_error"] = "SET 'failed' = 2\n"
			}
			header := regexp.MustCompile(`(?m)^CHART '([^']+)' '' '[^']+' 'calls/s' 'processes' '(system\.[^']+)' [^\n]*\n(?:CLABEL[^\n]*\n)*(?:DIMENSION[^\n]*\n)+`)
			charts := header.FindAllStringSubmatch(wire, -1)
			require.Len(t, charts, len(want), "%s", wire)
			for _, chart := range charts {
				dims, ok := want[chart[2]]
				require.True(t, ok, "unexpected context %s", chart[2])
				assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\n%sEND ", chart[1], dims))
				assert.Equal(t, strings.Count(dims, "SET "), strings.Count(chart[0], "'incremental'"))
			}
			assert.NotContains(t, wire, "system.process_status")
			assert.NotContains(t, wire, "ebpf.scope_capture_failures")
			if !report {
				assert.NotContains(t, wire, "system.task_error")
			}

			wire = job.Collect(reader, ebpftest.ReadResult[native.Snapshot]{Snapshot: sample, Err: errors.New("map read failed")})
			for _, chart := range charts {
				assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", chart[1]))
			}
			wire = job.Collect(reader, ebpftest.ReadResult[native.Snapshot]{Snapshot: sample})
			for _, chart := range charts {
				assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'", chart[1]))
			}
			job.Cleanup()
			assert.EqualValues(t, 1, reader.CloseCount())
		})
	}
}
