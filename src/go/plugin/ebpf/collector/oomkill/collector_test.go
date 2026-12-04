// SPDX-License-Identifier: GPL-3.0-or-later

package oomkill

import (
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/oomkill"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestOOMConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, workload.New())
	creator, ok := reg.Lookup("oomkill")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.True(t, creator.StoreFirst)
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

func TestManagedVictimCounts(t *testing.T) {
	c := New(workload.New())
	r := ebpftest.NewReader[uint64](t.Context())
	c.open = func() (native.Reader, error) {
		t.Fatal("configuration preflight attached OOM probes")
		return nil, nil
	}
	job := ebpftest.NewJob[uint64](t, "oomkill", c, c.UpdateEvery)
	c.open = func() (native.Reader, error) { return r, nil }
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	wire := job.Collect(r, ebpftest.ReadResult[uint64]{Snapshot: 2})
	var chart string
	for line := range strings.SplitSeq(wire, "\n") {
		if strings.HasPrefix(line, "CHART '") && strings.Contains(line, "'mem.oom_victims'") {
			chart = strings.Split(line, "'")[1]
			assert.Contains(t, line, "'victims/s'")
		}
	}
	require.NotEmpty(t, chart)
	assert.Contains(t, wire, "DIMENSION 'victims' 'victims' 'incremental'")
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'victims' = 0\n")
	assert.NotContains(t, wire, "'app.ebpf_oom_victims'")
	assert.NotContains(t, wire, "'cgroup.oom_victims'")
	assert.NotContains(t, wire, "'systemd.service.oom_victims'")

	wire = job.Collect(r, ebpftest.ReadResult[uint64]{Err: errors.New("map read failed")})
	assert.NotContains(t, wire, "BEGIN '"+chart+"'")
	wire = job.Collect(r, ebpftest.ReadResult[uint64]{Snapshot: 2})
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'victims' = 0\n")
	wire = job.Collect(r, ebpftest.ReadResult[uint64]{Snapshot: 2})
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'victims' = 2\n")
	wire = job.Collect(r, ebpftest.ReadResult[uint64]{Err: errors.New("map read failed")})
	assert.NotContains(t, wire, "BEGIN '"+chart+"'")
	wire = job.Collect(r, ebpftest.ReadResult[uint64]{Snapshot: 5})
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'victims' = 5\n")
	job.Cleanup()
	assert.EqualValues(t, 1, r.CloseCount())
}
