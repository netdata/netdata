// SPDX-License-Identifier: GPL-3.0-or-later

package process

import (
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/stretchr/testify/require"
)

type testScopeReader struct {
	*ebpftest.Reader[native.Snapshot]
	mu     sync.Mutex
	events []native.Event
}

func (r *testScopeReader) Drain() (native.Batch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	events := r.events
	r.events = nil
	return native.Batch{Events: events}, nil
}
func (r *testScopeReader) ReadScopeLoss() (native.ScopeLoss, error) { return native.ScopeLoss{}, nil }
func (r *testScopeReader) SetWitnessReader(native.ProcReader) error { return nil }

func TestScopeLossMetrics(t *testing.T) {
	ebpftest.CheckScopeLoss(t, "process", func(r *ebpftest.ScopeLossReader[native.Snapshot]) collectorapi.CollectorV2 {
		c := New(workload.New())
		c.CollectPIDs = true
		c.openScoped = func(bool) (native.ScopedReader, error) { return r, nil }
		return c
	})
}

func TestScopedChartsFromManagedJob(t *testing.T) {
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	r := &testScopeReader{Reader: ebpftest.NewReader[native.Snapshot](t.Context())}
	c := New(workload.New())
	c.CollectPIDs = true
	c.openScoped = func(bool) (native.ScopedReader, error) { return r, nil }
	job := ebpftest.NewJob[native.Snapshot](t, "process", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	connect := func(role string) net.Conn {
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
	apps, cgroups := connect("apps"), connect("cgroups")
	send(apps, `{"type":"reader","pidns":1,"tid":45}`)
	var ack [1]byte
	_, err := apps.Read(ack[:])
	require.NoError(t, err)
	require.Equal(t, byte('R'), ack[0])

	send(cgroups, `{"type":"cgroups","rows":[{"cgroup":12,"id":"cgroup_test","labels":{"container_name":"worker"}},{"cgroup":13,"id":"systemd_test","service":true}]}`)
	send(cgroups, `{"type":"end"}`)
	reader := native.ProcReader{PIDNamespace: 1, TID: 45}
	p := native.ProcessIdentity{TGID: 7, StartBootNS: 77}
	r.mu.Lock()
	r.events = []native.Event{
		{Kind: native.ProcWitness, TimeNS: 2, Process: p, SubjectPID: 7, Reader: reader},
		{Kind: native.ProcWitness, TimeNS: 3, Process: p, SubjectPID: 7, Reader: reader},
		{Kind: native.ThreadStart, Process: p, TimeNS: 5, CgroupID: 12},
		{Kind: native.TaskExit, TimeNS: 8, CgroupID: 13, Process: p, ExitID: native.ExitIdentity{Sequence: 1}},
	}
	r.mu.Unlock()
	send(apps, `{"type":"apps","rows":[{"pid":7,"from":1,"to":4,"id":"test","name":"Test Worker"}]}`)
	send(apps, `{"type":"end","time":9}`)

	contexts := []string{"system.exit", "app.ebpf_thread_start", "app.ebpf_task_released", "cgroup.thread_create", "systemd.service.task_exit"}
	var wire strings.Builder
	require.Eventually(t, func() bool {
		wire.WriteString(job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{
			Snapshot: native.Snapshot{Threads: 1, Exited: 1},
		}))
		for _, name := range contexts {
			if !strings.Contains(wire.String(), "'"+name+"'") {
				return false
			}
		}
		return true
	}, 5*time.Second, time.Millisecond)
	require.Contains(t, wire.String(), "'calls/s'")
	require.Contains(t, wire.String(), "DIMENSION 'calls' 'calls' 'incremental'")
	require.Contains(t, wire.String(), "'app_group' 'Test Worker'")
	require.Contains(t, wire.String(), "'container_name' 'worker'")
	require.NotContains(t, wire.String(), ".task_error'")
	job.Cleanup()
	require.EqualValues(t, 1, r.CloseCount())
}

func TestScopeListenerFailureClosesReader(t *testing.T) {
	t.Setenv("NETDATA_RUN_DIR", "relative/path")
	r := &testScopeReader{Reader: ebpftest.NewReader[native.Snapshot](t.Context())}
	c := New(workload.New())
	c.CollectPIDs = true
	c.openScoped = func(bool) (native.ScopedReader, error) { return r, nil }
	err := c.Run(t.Context(), func() { t.Fatal("ready after listen failed") })
	require.ErrorContains(t, err, "invalid Netdata run directory")
	require.EqualValues(t, 1, r.CloseCount())
}
