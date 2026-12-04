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
	mu     sync.Mutex
	events []process.Event
}

func (r *scopedReader) SetWitnessReader(process.ProcReader) error { return nil }

func (r *scopedReader) Drain() (process.Batch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	batch := process.Batch{
		Events: r.events,
	}
	r.events = nil
	return batch, nil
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
	completion := func(kind process.EventKind, timestamp, cgroup uint64, result int64) process.Event {
		return process.Event{
			Kind:     kind,
			TimeNS:   timestamp,
			CgroupID: cgroup,
			Process:  caller,
			ImageID:  9,
			Result:   result,
		}
	}
	r.mu.Lock()
	for _, at := range []uint64{20, 21} {
		witness.TimeNS = at
		r.events = append(r.events, witness)
	}
	r.events = append(r.events,
		completion(process.VFSRead, 22, 17, 3),
		completion(process.VFSRead, 23, 17, -5),
		completion(process.VFSRead, 24, 21, 0),
		completion(process.VFSWrite, 25, 21, 8195),
		completion(process.VFSOpen, 26, 17, 0),
		completion(process.VFSCreate, 27, 21, -17),
		completion(process.VFSUnlink, 28, 17, -2),
		completion(process.VFSFsync, 29, 21, -5),
	)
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
