// SPDX-License-Identifier: GPL-3.0-or-later

package shm

import (
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/shm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestSHMConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, workload.New())
	creator, ok := reg.Lookup("shm")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	assert.Equal(t, 10, creator.UpdateEvery)
	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":3,"collect_pids":true}`), []byte("update_every: 3\ncollect_pids: true\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	assert.ErrorContains(t, yaml.Unmarshal([]byte("vnode: other\n"), c), "collects only from the local host")
	c.UpdateEvery = 0
	assert.Error(t, c.Init(t.Context()))
}

func TestManagedSHM(t *testing.T) {
	c := New(workload.New())
	r := ebpftest.NewReader[native.Snapshot](t.Context())
	c.open = func() (native.Reader, error) {
		t.Fatal("configuration preflight attached shm probes")
		return nil, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, "shm", c, c.UpdateEvery)
	c.open = func() (native.Reader, error) { return r, nil }
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	wire := job.Collect(r, ebpftest.ReadResult[native.Snapshot]{Snapshot: native.Snapshot{Get: 7, At: 12, Dt: 5, Ctl: 2}})
	var chart string
	for line := range strings.SplitSeq(wire, "\n") {
		if strings.HasPrefix(line, "CHART '") && strings.Contains(line, "'system.shared_memory_calls'") {
			chart = strings.Split(line, "'")[1]
			assert.Contains(t, line, "'calls/s'")
		}
	}
	require.NotEmpty(t, chart)
	for _, dim := range []string{"get", "at", "dt", "ctl"} {
		assert.Contains(t, wire, "DIMENSION '"+dim+"' '"+dim+"' 'incremental'")
	}
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'get' = 7\nSET 'at' = 12\nSET 'dt' = 5\nSET 'ctl' = 2\n")
	assert.NotContains(t, wire, "'cgroup.shared_memory_calls'")
	assert.NotContains(t, wire, "ebpf.scope_capture_failures")
	wire = job.Collect(r, ebpftest.ReadResult[native.Snapshot]{Err: errors.New("map read failed")})
	assert.NotContains(t, wire, "BEGIN '"+chart+"'")
	wire = job.Collect(r, ebpftest.ReadResult[native.Snapshot]{Snapshot: native.Snapshot{Get: 10, At: 15, Dt: 8, Ctl: 3}})
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'get' = 10\nSET 'at' = 15\nSET 'dt' = 8\nSET 'ctl' = 3\n")
	job.Cleanup()
	assert.EqualValues(t, 1, r.CloseCount())
}
