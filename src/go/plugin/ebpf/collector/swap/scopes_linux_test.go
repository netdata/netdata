// SPDX-License-Identifier: GPL-3.0-or-later

package swap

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
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/swap"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/stretchr/testify/require"
)

type scopedReader struct {
	*ebpftest.Reader[native.Snapshot]
	mu       sync.Mutex
	events   []process.Event
	ownerErr error
}

func (r *scopedReader) SetWitnessReader(process.ProcReader) error { return nil }
func (r *scopedReader) CgroupAttribution() error                  { return r.ownerErr }

func (r *scopedReader) Drain() (process.Batch, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := process.Batch{Events: r.events}
	r.events = nil
	return b, nil
}

func TestSwapScopes(t *testing.T) {
	t.Run("with_owner", func(t *testing.T) { testSwapScopes(t, nil) })
	t.Run("without_owner", func(t *testing.T) { testSwapScopes(t, errors.New("unknown memory charge")) })
}

func testSwapScopes(t *testing.T, ownerErr error) {
	t.Helper()
	run := t.TempDir()
	t.Setenv("NETDATA_RUN_DIR", run)
	r := &scopedReader{Reader: ebpftest.NewReader[native.Snapshot](t.Context()), ownerErr: ownerErr}
	c := New(workload.New())
	c.CollectPIDs = true
	c.openScoped = func() (native.ScopedReader, error) { return r, nil }
	job := ebpftest.NewJob[native.Snapshot](t, "swap", c, c.UpdateEvery)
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
	send(groups, `{"type":"cgroups","rows":[{"cgroup":17,"id":"container"},{"cgroup":21,"id":"service","service":true}]}`)
	send(groups, `{"type":"end"}`)
	send(apps, `{"type":"reader","pidns":1,"tid":7}`)
	var ack [1]byte
	_, err := apps.Read(ack[:])
	require.NoError(t, err)
	require.Equal(t, byte('R'), ack[0])

	caller := process.ProcessIdentity{TGID: 10, StartBootNS: 13}
	witness := process.Event{Kind: process.ProcWitness, Reader: process.ProcReader{PIDNamespace: 1, TID: 7}, Process: caller, ImageID: 9, SubjectPID: 10}
	r.mu.Lock()
	for _, at := range []uint64{20, 21} {
		witness.TimeNS = at
		r.events = append(r.events, witness)
	}
	r.events = append(r.events,
		process.Event{Kind: process.SwapRead, TimeNS: 22, CgroupID: 17, Process: caller, ImageID: 9},
		process.Event{Kind: process.SwapWrite, TimeNS: 23, CgroupID: 21, Process: caller, ImageID: 9},
		process.Event{Kind: process.SwapWrite, TimeNS: 24, CgroupID: 21},
	)
	r.mu.Unlock()
	send(apps, `{"type":"apps","rows":[{"pid":10,"from":19,"to":21,"id":"worker","name":"Worker"}]}`)
	send(apps, `{"type":"end","time":25}`)

	// The two publishers run independently of the sample clock. Find the
	// chart IDs in their declarations, then inspect one complete collection.
	ids := make(map[string]string)
	require.Eventually(t, func() bool {
		wire := job.Collect(r.Reader, ebpftest.ReadResult[native.Snapshot]{Snapshot: native.Snapshot{ReadCalls: 1, WriteCalls: 2}})
		for line := range strings.SplitSeq(wire, "\n") {
			if strings.HasPrefix(line, "CHART '") {
				fields := strings.Split(line, "'")
				if len(fields) > 11 {
					ids[fields[11]] = fields[1]
				}
			}
		}
		want := map[string]string{
			"app.ebpf_call_swap_readpage": "SET 'calls' = 1", "app.ebpf_call_swap_writepage": "SET 'calls' = 1",
		}
		if ownerErr == nil {
			want["cgroup.swap_read"], want["cgroup.swap_write"] = "SET 'read' = 1", "SET 'write' = 0"
			want["systemd.service.swap_read"], want["systemd.service.swap_write"] = "SET 'calls' = 0", "SET 'calls' = 2"
		}
		for ctx, sample := range want {
			id, ok := ids[ctx]
			if !ok || !strings.Contains(wire, "BEGIN '"+id+"'\n"+sample+"\n") {
				return false
			}
		}
		return true
	}, 5*time.Second, 5*time.Millisecond)
	if ownerErr != nil {
		for _, ctx := range []string{"cgroup.swap_read", "cgroup.swap_write", "systemd.service.swap_read", "systemd.service.swap_write"} {
			require.NotContains(t, ids, ctx)
		}
	}
	job.Cleanup()
	require.EqualValues(t, 1, r.CloseCount())
}
