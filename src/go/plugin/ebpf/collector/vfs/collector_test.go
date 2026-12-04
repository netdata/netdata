// SPDX-License-Identifier: GPL-3.0-or-later

package vfs

import (
	"errors"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestVFSConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, workload.New())
	creator, ok := reg.Lookup("vfs")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	assert.Equal(t, 10, creator.UpdateEvery)
	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{
		UpdateEvery: 10,
	}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":3,"collect_pids":true,"report_errors":true}`),
		[]byte("update_every: 3\ncollect_pids: true\nreport_errors: true\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	assert.ErrorContains(t, yaml.Unmarshal([]byte("vnode: other\n"), c), "collects only from the local host")
	c.UpdateEvery = 0
	assert.Error(t, c.Init(t.Context()))
}

func TestManagedVFSHost(t *testing.T) {
	for name, reportErrors := range map[string]bool{"default": false, "show_errors": true} {
		t.Run(name, func(t *testing.T) {
			c := New(workload.New())
			c.ReportErrors = reportErrors
			c.open = func() (native.Reader, error) {
				t.Fatal("configuration preflight attached VFS probes")
				return nil, nil
			}
			r := ebpftest.NewReader[native.Snapshot](t.Context())
			job := ebpftest.NewJob[native.Snapshot](t, "vfs", c, c.UpdateEvery)
			attaching, release := make(chan struct{}), make(chan struct{})
			c.open = func() (native.Reader, error) {
				return ebpftest.WaitForAttach[native.Reader](t.Context(), r, attaching, release)
			}
			job.Start()
			ebpftest.Receive(t, attaching)
			select {
			case <-job.Run.StartupDone():
				t.Error("job published readiness before attachment")
			default:
			}
			close(release)
			ebpftest.Receive(t, job.Run.StartupDone())
			require.NoError(t, job.Run.StartupErr())

			snapshot := native.Snapshot{
				Calls: [native.OperationCount]uint64{
					native.Read: 8, native.Write: 7, native.OpenFile: 6, native.Create: 5, native.Unlink: 4, native.Fsync: 3,
				},
				Errors: [native.OperationCount]uint64{
					native.Read: 1, native.Write: 2, native.OpenFile: 3, native.Create: 4, native.Unlink: 0, native.Fsync: 1,
				},
				ReadBytes:  4097,
				WriteBytes: 8195,
			}
			wire := job.Collect(r, ebpftest.ReadResult[native.Snapshot]{
				Snapshot: snapshot,
			})
			calls, callsDef := chartDeclaration(wire, "filesystem.vfs_calls")
			throughput, throughputDef := chartDeclaration(wire, "filesystem.vfs_io_bytes")
			require.NotEmpty(t, calls)
			require.NotEmpty(t, throughput)
			assert.Contains(t, callsDef, "'calls/s'")
			assert.Contains(t, throughputDef, "'bytes/s'")
			assert.Contains(t, throughputDef, "DIMENSION 'read' 'read' 'incremental' '1' '1'")
			assert.Contains(t, throughputDef, "DIMENSION 'write' 'write' 'incremental' '-1' '1'")
			assert.Equal(
				t,
				"SET 'read' = 8\nSET 'write' = 7\nSET 'open' = 6\nSET 'create' = 5\nSET 'unlink' = 4\nSET 'fsync' = 3\n",
				chartSample(wire, calls),
			)
			assert.Equal(t, "SET 'read' = 4097\nSET 'write' = 8195\n", chartSample(wire, throughput))
			assert.NotContains(t, wire, "'app.ebpf_vfs_calls'")
			assert.NotContains(t, wire, "'cgroup.vfs_calls'")
			assert.NotContains(t, wire, "'systemd.service.vfs_calls'")
			failures, failuresDef := chartDeclaration(wire, "filesystem.vfs_errors")
			if reportErrors {
				require.NotEmpty(t, failures)
				assert.Contains(t, failuresDef, "'errors/s'")
				assert.Equal(
					t,
					"SET 'read' = 1\nSET 'write' = 2\nSET 'open' = 3\nSET 'create' = 4\nSET 'unlink' = 0\nSET 'fsync' = 1\n",
					chartSample(wire, failures),
				)
			} else {
				assert.Empty(t, failures)
			}

			wire = job.Collect(r, ebpftest.ReadResult[native.Snapshot]{
				Err: errors.New("map read failed"),
			})
			assert.Empty(t, chartSample(wire, calls))
			assert.Empty(t, chartSample(wire, throughput))
			snapshot.ReadBytes += 3
			wire = job.Collect(r, ebpftest.ReadResult[native.Snapshot]{
				Snapshot: snapshot,
			})
			assert.Equal(t, "SET 'read' = 4100\nSET 'write' = 8195\n", chartSample(wire, throughput))
			job.Cleanup()
			assert.EqualValues(t, 1, r.CloseCount())
		})
	}
}

func chartDeclaration(wire, context string) (string, string) {
	for block := range strings.SplitSeq(wire, "CHART '") {
		header, _, _ := strings.Cut(block, "\n")
		if strings.Contains(header, "'"+context+"'") {
			id, _, _ := strings.Cut(header, "'")
			definition, _, _ := strings.Cut(block, "\nBEGIN ")
			return id, definition
		}
	}
	return "", ""
}

func chartSample(wire, id string) string {
	if id == "" {
		return ""
	}
	_, block, found := strings.Cut(wire, "BEGIN '"+id+"'")
	if !found {
		return ""
	}
	_, sample, _ := strings.Cut(block, "\n")
	body, _, found := strings.Cut(sample, "\nEND")
	if !found {
		return ""
	}
	return body + "\n"
}
