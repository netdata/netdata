// SPDX-License-Identifier: GPL-3.0-or-later

package swap

import (
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/swap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestSwapConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, workload.New())
	creator, ok := reg.Lookup("swap")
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

func TestManagedSwap(t *testing.T) {
	c := New(workload.New())
	r := ebpftest.NewReader[native.Snapshot](t.Context())
	c.open = func() (native.Reader, error) {
		t.Fatal("configuration preflight attached swap probes")
		return nil, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, "swap", c, c.UpdateEvery)
	c.open = func() (native.Reader, error) { return r, nil }
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	wire := job.Collect(r, ebpftest.ReadResult[native.Snapshot]{Snapshot: native.Snapshot{ReadCalls: 7, WriteCalls: 12}})
	var chart string
	for line := range strings.SplitSeq(wire, "\n") {
		if strings.HasPrefix(line, "CHART '") && strings.Contains(line, "'mem.swapcalls'") {
			chart = strings.Split(line, "'")[1]
			assert.Contains(t, line, "'calls/s'")
		}
	}
	require.NotEmpty(t, chart)
	assert.Contains(t, wire, "DIMENSION 'read' 'read' 'incremental'")
	assert.Contains(t, wire, "DIMENSION 'write' 'write' 'incremental'")
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'read' = 7\nSET 'write' = 12\n")
	assert.NotContains(t, wire, "'cgroup.swap_read'")
	wire = job.Collect(r, ebpftest.ReadResult[native.Snapshot]{Err: errors.New("map read failed")})
	assert.NotContains(t, wire, "BEGIN '"+chart+"'")
	wire = job.Collect(r, ebpftest.ReadResult[native.Snapshot]{Snapshot: native.Snapshot{ReadCalls: 10, WriteCalls: 15}})
	assert.Contains(t, wire, "BEGIN '"+chart+"'\nSET 'read' = 10\nSET 'write' = 15\n")
	job.Cleanup()
	assert.EqualValues(t, 1, r.CloseCount())
}
