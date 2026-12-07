// SPDX-License-Identifier: GPL-3.0-or-later

package vfs

import (
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/vfs"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type scopedReader struct {
	*testReader
	mu        sync.Mutex
	witnesses []native.Witness
	cgroups   []native.CgroupCounter
}

func (r *scopedReader) SetWitnessReader(process.ProcReader) error { return nil }

func (r *scopedReader) Drain() (native.WitnessBatch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	batch := native.WitnessBatch{Witnesses: r.witnesses}
	r.witnesses = nil
	return batch, nil
}

func (r *scopedReader) ReadApps() ([]native.AppCounter, error) { return nil, nil }

func (r *scopedReader) ReadTerminalApps() ([]native.AppCounter, error)  { return nil, nil }
func (r *scopedReader) DeleteApp(process.ProcessIdentity, uint64) error { return nil }
func (r *scopedReader) DeleteCgroup(uint64) error                       { return nil }

func (r *scopedReader) ReadCgroups() ([]native.CgroupCounter, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cgroups, nil
}

func (r *scopedReader) ScopeFailures() (native.ScopeFailures, error) {
	return native.ScopeFailures{}, nil
}

func TestManagedVFSScopes(t *testing.T) {
	t.Run("with_fsync", func(t *testing.T) { testManagedVFSScopes(t, nil) })
	t.Run("without_fsync", func(t *testing.T) {
		testManagedVFSScopes(t, errors.New("full file sync was not observed"))
	})
}

func testManagedVFSScopes(t *testing.T, fsyncErr error) {
	t.Helper()
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	r := &scopedReader{
		testReader: &testReader{
			Reader:   ebpftest.NewReader[native.Snapshot](t.Context()),
			fsyncErr: fsyncErr,
		},
	}
	c := New(workload.New())
	c.CollectPIDs, c.ReportErrors = true, true
	c.openScoped = func() (native.ScopedReader, error) { return r, nil }
	job := ebpftest.NewJob[native.Snapshot](t, "vfs", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	dial := func(role string) net.Conn {
		t.Helper()
		conn, err := net.Dial("unixpacket", filepath.Join(run, "ebpf-process", role+".sock"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(5*time.Second)))
		return conn
	}
	send := func(conn net.Conn, packet string) {
		t.Helper()
		_, err := conn.Write([]byte(packet))
		require.NoError(t, err)
	}

	groups, apps := dial("cgroups"), dial("apps")
	send(
		groups,
		`{"type":"cgroups","rows":[{"cgroup":17,"id":"container","labels":{"container_name":"VFS container"}},{"cgroup":21,"id":"writer.service","service":true}]}`,
	)
	send(groups, `{"type":"end"}`)
	send(apps, `{"type":"reader","pidns":1,"tid":7}`)
	var ack [1]byte
	_, err := apps.Read(ack[:])
	require.NoError(t, err)
	require.Equal(t, byte('R'), ack[0])

	caller := process.ProcessIdentity{
		TGID:        10,
		StartBootNS: 13,
	}
	witness := process.Event{
		Kind: process.ProcWitness,
		Reader: process.ProcReader{
			PIDNamespace: 1,
			TID:          7,
		},
		Process:    caller,
		ImageID:    9,
		SubjectPID: 10,
	}
	r.mu.Lock()
	appTotals := native.Snapshot{
		Calls:     [native.OperationCount]uint64{3, 1, 1, 1, 1, 1},
		Errors:    [native.OperationCount]uint64{1, 0, 0, 1, 1, 1},
		ReadBytes: 3, WriteBytes: 8195,
	}
	witness.TimeNS = 20
	r.witnesses = append(r.witnesses, native.Witness{Event: witness, CountsValid: true})
	witness.TimeNS = 21
	r.witnesses = append(r.witnesses, native.Witness{Event: witness, Counts: appTotals, CountsValid: true})
	r.cgroups = []native.CgroupCounter{
		{ID: 17, CountsValid: true, Counts: native.Snapshot{
			Calls:     [native.OperationCount]uint64{2, 0, 1, 0, 1, 0},
			Errors:    [native.OperationCount]uint64{1, 0, 0, 0, 1, 0},
			ReadBytes: 3,
		}},
		{ID: 21, CountsValid: true, Counts: native.Snapshot{
			Calls:      [native.OperationCount]uint64{1, 1, 0, 1, 0, 1},
			Errors:     [native.OperationCount]uint64{0, 0, 0, 1, 0, 1},
			WriteBytes: 8195,
		}},
	}
	r.mu.Unlock()
	send(apps, `{"type":"apps","rows":[{"pid":10,"from":19,"to":21,"id":"worker","name":"VFS worker"}]}`)
	send(apps, `{"type":"end","time":30}`)

	want := map[string]struct {
		sample string
		labels []string
	}{
		"app.ebpf_vfs_calls": {
			sample: "SET 'read' = 3\nSET 'write' = 1\nSET 'open' = 1\nSET 'create' = 1\nSET 'unlink' = 1\nSET 'fsync' = 1\n",
			labels: []string{"'app_id' 'worker'", "'app_group' 'VFS worker'"},
		},
		"app.ebpf_vfs_errors": {
			sample: "SET 'read' = 1\nSET 'write' = 0\nSET 'open' = 0\nSET 'create' = 1\nSET 'unlink' = 1\nSET 'fsync' = 1\n",
		},
		"app.ebpf_vfs_io_bytes": {
			sample: "SET 'read' = 3\nSET 'write' = 8195\n",
		},
		"cgroup.vfs_calls": {
			sample: "SET 'read' = 2\nSET 'write' = 0\nSET 'open' = 1\nSET 'create' = 0\nSET 'unlink' = 1\nSET 'fsync' = 0\n",
			labels: []string{"'scope_target' 'container'", "'cgroup_id' '17'", "'container_name' 'VFS container'"},
		},
		"cgroup.vfs_errors": {
			sample: "SET 'read' = 1\nSET 'write' = 0\nSET 'open' = 0\nSET 'create' = 0\nSET 'unlink' = 1\nSET 'fsync' = 0\n",
		},
		"cgroup.vfs_io_bytes": {
			sample: "SET 'read' = 3\nSET 'write' = 0\n",
		},
		"systemd.service.vfs_calls": {
			sample: "SET 'read' = 1\nSET 'write' = 1\nSET 'open' = 0\nSET 'create' = 1\nSET 'unlink' = 0\nSET 'fsync' = 1\n",
			labels: []string{"'scope_target' 'writer.service'", "'cgroup_id' '21'"},
		},
		"systemd.service.vfs_errors": {
			sample: "SET 'read' = 0\nSET 'write' = 0\nSET 'open' = 0\nSET 'create' = 1\nSET 'unlink' = 0\nSET 'fsync' = 1\n",
		},
		"systemd.service.vfs_io_bytes": {
			sample: "SET 'read' = 0\nSET 'write' = 8195\n",
		},
	}

	// Classifier feeds run separately from collection. Capture declarations
	// when they first arrive and compare the totals from one complete cycle.
	ids := make(map[string]string)
	definitions := make(map[string]string)
	require.EventuallyWithT(t, func(collect *assert.CollectT) {
		wire := job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{})
		for context, expected := range want {
			if id, def := chartDeclaration(wire, context); id != "" {
				ids[context], definitions[context] = id, def
			}
			assert.NotEmpty(collect, ids[context], context)
			sample := chartSample(wire, ids[context])
			if strings.HasSuffix(context, "_io_bytes") {
				assert.Equal(collect, expected.sample, sample, context)
			} else {
				assertOperationChart(collect, sample, definitions[context], fsyncErr == nil, expected.sample)
			}
			for _, label := range expected.labels {
				assert.Contains(collect, definitions[context], label, context)
			}
		}
	}, 5*time.Second, 5*time.Millisecond)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	job.Cleanup()
	require.EqualValues(t, 1, r.CloseCount())
	require.Equal(t, 1, r.fsyncChecks)
}
