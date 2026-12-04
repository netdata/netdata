// SPDX-License-Identifier: GPL-3.0-or-later

package oomkill

import (
	"fmt"
	"maps"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/oomkill"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/stretchr/testify/require"
)

type testScopedReader struct {
	*ebpftest.Reader[uint64]
	mu     sync.Mutex
	events []process.Event
}

func (r *testScopedReader) SetWitnessReader(process.ProcReader) error { return nil }

func (r *testScopedReader) Drain() (process.Batch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	batch := process.Batch{Events: r.events}
	r.events = nil
	return batch, nil
}

func (r *testScopedReader) publish(events ...process.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, events...)
}

func TestManagedScopedVictimCounts(t *testing.T) {
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	r := &testScopedReader{Reader: ebpftest.NewReader[uint64](t.Context())}
	c := New(workload.New())
	c.CollectPIDs = true
	c.openScoped = func() (native.ScopedReader, error) { return r, nil }
	job := ebpftest.NewJob[uint64](t, "oomkill", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	dial := func(role string) net.Conn {
		t.Helper()
		conn, err := net.Dial("unixpacket", filepath.Join(run, "ebpf-process", role+".sock"))
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(15*time.Second)))
		return conn
	}
	send := func(conn net.Conn, packet string) {
		t.Helper()
		_, err := conn.Write([]byte(packet))
		require.NoError(t, err)
	}
	apps, cgroups := dial("apps"), dial("cgroups")
	send(apps, `{"type":"reader","pidns":1,"tid":7}`)
	var ack [1]byte
	_, err := apps.Read(ack[:])
	require.NoError(t, err)
	require.Equal(t, byte('R'), ack[0])

	send(cgroups, `{"type":"cgroups","rows":[
		{"cgroup":17,"id":"container","labels":{"container_name":"OOM worker"}},
		{"cgroup":21,"id":"worker.service","service":true}
	]}`)
	send(cgroups, `{"type":"end"}`)

	witness := func(pid uint32, from uint64) {
		first := process.Event{
			Kind:       process.ProcWitness,
			TimeNS:     from,
			Process:    process.ProcessIdentity{TGID: pid, StartBootNS: 13},
			ImageID:    9,
			Reader:     process.ProcReader{PIDNamespace: 1, TID: 7},
			SubjectPID: pid,
		}
		second := first
		second.TimeNS++
		r.publish(first, second)
	}
	for _, pid := range []uint32{10, 11, 12, 13} {
		witness(pid, 20)
	}
	send(apps, `{"type":"apps","rows":[
		{"pid":10,"from":19,"to":21,"id":"worker","name":"OOM Worker"},
		{"pid":11,"from":19,"to":21,"id":"worker","name":"OOM Worker"},
		{"pid":12,"from":19,"to":21,"id":"worker","name":"OOM Worker"},
		{"pid":13,"from":19,"to":21,"id":"worker","name":"OOM Worker"}
	]}`)
	send(apps, `{"type":"end","time":22}`)

	labels := map[string][]string{
		"mem.oom_victims":             nil,
		"app.ebpf_oom_victims":        {"'app_id' 'worker'", "'app_group' 'OOM Worker'"},
		"cgroup.oom_victims":          {"'scope_target' 'container'", "'cgroup_id' '17'", "'container_name' 'OOM worker'"},
		"systemd.service.oom_victims": {"'scope_target' 'worker.service'", "'cgroup_id' '21'"},
	}
	ids := make(map[string]string)
	collect := func(host uint64, want map[string]uint64) {
		t.Helper()
		var actual map[string]string
		expected := make(map[string]string, len(want))
		for context, total := range want {
			expected[context] = fmt.Sprintf("SET 'victims' = %d", total)
		}
		// Collection can run before either publisher's scan is applied.
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			wire := job.Collect(r.Reader, ebpftest.ReadResult[uint64]{Snapshot: host})
			for block := range strings.SplitSeq(wire, "CHART '") {
				header, _, _ := strings.Cut(block, "\n")
				for context, chartLabels := range labels {
					if !strings.Contains(header, "'"+context+"'") {
						continue
					}
					ids[context], _, _ = strings.Cut(header, "'")
					definition, _, _ := strings.Cut(block, "\nBEGIN ")
					require.Contains(t, header, "'victims/s'", context)
					require.Contains(t, definition, "DIMENSION 'victims' 'victims' 'incremental'", context)
					for _, label := range chartLabels {
						require.Contains(t, definition, label, context)
					}
				}
			}
			actual = make(map[string]string, len(want))
			for context, id := range ids {
				_, sample, found := strings.Cut(wire, "BEGIN '"+id+"'")
				if found {
					_, body, _ := strings.Cut(sample, "\n")
					actual[context], _, _ = strings.Cut(body, "\nEND")
				}
			}
			if maps.Equal(actual, expected) {
				return
			}
		}
		require.Equal(t, expected, actual)
	}

	collect(0, map[string]uint64{
		"mem.oom_victims": 0, "app.ebpf_oom_victims": 0, "cgroup.oom_victims": 0, "systemd.service.oom_victims": 0,
	})

	mark := func(pid uint32, at, cgroup uint64) process.Event {
		return process.Event{
			Kind:     process.OOMVictim,
			TimeNS:   at,
			Process:  process.ProcessIdentity{TGID: pid, StartBootNS: 13},
			ImageID:  9,
			CgroupID: cgroup,
		}
	}
	r.publish(mark(10, 23, 17), mark(11, 24, 17), mark(12, 25, 21), mark(99, 26, 0))
	// All three verified victims are gone from the next scan. The fourth mark
	// has no verified workload and must only increase the host total.
	witness(13, 30)
	send(apps, `{"type":"apps","rows":[{"pid":13,"from":29,"to":31,"id":"worker","name":"OOM Worker"}]}`)
	send(apps, `{"type":"end","time":32}`)

	want := map[string]uint64{
		"mem.oom_victims": 4, "app.ebpf_oom_victims": 3, "cgroup.oom_victims": 2, "systemd.service.oom_victims": 1,
	}
	collect(4, want)
	collect(4, want)
	job.Cleanup()
	require.EqualValues(t, 1, r.CloseCount())
}
