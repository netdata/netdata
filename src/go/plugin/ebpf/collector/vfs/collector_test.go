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

type testReader struct {
	*ebpftest.Reader[native.Snapshot]
	fsyncErr    error
	fsyncChecks int
}

func (r *testReader) FsyncError() error {
	r.fsyncChecks++
	return r.fsyncErr
}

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
	for name, tc := range map[string]struct {
		reportErrors bool
		fsyncErr     error
	}{
		"default":       {},
		"show_errors":   {reportErrors: true},
		"without_fsync": {reportErrors: true, fsyncErr: errors.New("full file sync was not observed")},
	} {
		t.Run(name, func(t *testing.T) {
			c := New(workload.New())
			c.ReportErrors = tc.reportErrors
			c.open = func() (native.Reader, error) {
				t.Fatal("configuration preflight attached VFS probes")
				return nil, nil
			}
			r := &testReader{
				Reader:   ebpftest.NewReader[native.Snapshot](t.Context()),
				fsyncErr: tc.fsyncErr,
			}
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
			wire := job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{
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
			assertOperationChart(
				t,
				chartSample(wire, calls),
				callsDef,
				tc.fsyncErr == nil,
				"SET 'read' = 8\nSET 'write' = 7\nSET 'open' = 6\nSET 'create' = 5\nSET 'unlink' = 4\nSET 'fsync' = 3\n",
			)
			assert.Equal(t, "SET 'read' = 4097\nSET 'write' = 8195\n", chartSample(wire, throughput))
			assert.NotContains(t, wire, "'app.ebpf_vfs_calls'")
			assert.NotContains(t, wire, "'cgroup.vfs_calls'")
			assert.NotContains(t, wire, "'systemd.service.vfs_calls'")
			failures, failuresDef := chartDeclaration(wire, "filesystem.vfs_errors")
			if tc.reportErrors {
				require.NotEmpty(t, failures)
				assert.Contains(t, failuresDef, "'errors/s'")
				assertOperationChart(
					t,
					chartSample(wire, failures),
					failuresDef,
					tc.fsyncErr == nil,
					"SET 'read' = 1\nSET 'write' = 2\nSET 'open' = 3\nSET 'create' = 4\nSET 'unlink' = 0\nSET 'fsync' = 1\n",
				)
			} else {
				assert.Empty(t, failures)
			}

			wire = job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{
				Err: errors.New("map read failed"),
			})
			assert.Empty(t, chartSample(wire, calls))
			assert.Empty(t, chartSample(wire, throughput))
			snapshot.ReadBytes += 3
			wire = job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{
				Snapshot: snapshot,
			})
			assert.Equal(t, "SET 'read' = 4100\nSET 'write' = 8195\n", chartSample(wire, throughput))
			job.Cleanup()
			assert.EqualValues(t, 1, r.CloseCount())
			assert.Equal(t, 1, r.fsyncChecks)
		})
	}
}

func assertOperationChart(t assert.TestingT, actual, definition string, fsyncAvailable bool, expected string) {
	const fsyncDimension = "DIMENSION 'fsync'"
	if fsyncAvailable {
		assert.Contains(t, definition, fsyncDimension+" 'fsync' 'incremental'")
	} else {
		assert.NotContains(t, definition, fsyncDimension)
		expected, _, _ = strings.Cut(expected, "SET 'fsync' = ")
	}
	assert.Equal(t, expected, actual)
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
