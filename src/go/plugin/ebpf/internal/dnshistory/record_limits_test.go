// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStateLockPrecedesJournal(t *testing.T) {
	s := NewIsolated()
	LaunchTestOwner(t, s, serveIdle)
	lease := filelock.New(s.boot.State)
	locked, err := lease.Lock("ebpf-dns-history-helper")
	require.NoError(t, err)
	require.True(t, locked)
	defer lease.UnlockAll()
	// Put an actual capture in the FIFO before the first attempt.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := s.Begin(defaultPolicy())
	r.Record(transaction(time.Now().UnixMicro(), "waiting.example"))
	r.End()
	go s.Run(ctx)
	require.Eventually(t, func() bool {
		s.gate.Lock()
		defer s.gate.Unlock()
		return s.stage == "owner_busy" && !s.ready
	}, 3*time.Second, 5*time.Millisecond)
	require.NoDirExists(t, s.dir)
	c, _, _ := historySnapshot(s)
	require.Equal(t, uint64(1), c.pending())
	require.Zero(t, c.exposed)
	lease.UnlockAll()
	require.Eventually(t, func() bool { c, _, _ := historySnapshot(s); return c.synced == 1 }, 5*time.Second, 10*time.Millisecond)
	cancel()
	deadline, stop := context.WithTimeout(t.Context(), 2*time.Second)
	defer stop()
	require.NoError(t, s.Finalize(deadline))
}

func TestIdleOwnerContentionBlocksScanUntilInventoryRecovers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewIsolated()
		var scans int
		LaunchTestOwner(t, s, func(ctx context.Context, conn net.Conn, id uint64, owner *Store) error {
			return owner.ServeQueries(ctx, conn, id, func(context.Context, funcapi.RawMethodRequest) QueryResult {
				scans++
				return QueryResult{Response: funcapi.RawResponse(map[string]any{"status": 200})}
			})
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); _ = s.Finalize(t.Context()) }()
		go s.Run(ctx)
		synctest.Wait()
		_, id, ready := historySnapshot(s)
		require.True(t, ready)
		require.NoDirExists(t, s.dir)
		require.NoError(t, os.MkdirAll(s.dir, 0750))
		lease := filelock.New(s.dir)
		locked, err := lease.Lock(ownerLockName)
		require.NoError(t, err)
		require.True(t, locked)
		defer lease.UnlockAll()
		time.Sleep(workerTick + time.Second)
		synctest.Wait()
		req := funcapi.RawMethodRequest{Method: QueryMethod, Permissions: "0x0013", Info: true}
		require.Equal(t, 503, s.Query(ctx, req).Response.RawResponse["status"])
		require.Zero(t, scans)
		lease.UnlockAll()
		time.Sleep(workerTick + time.Second)
		synctest.Wait()
		require.Equal(t, 200, s.Query(ctx, req).Response.RawResponse["status"])
		require.Equal(t, 1, scans)
		_, current, _ := historySnapshot(s)
		require.Equal(t, id, current)
	})
}

func TestOwnerSettlesAtCreditLimit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failSync bool
	}{
		{name: "synced"},
		{name: "unconfirmed", failSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClock()
			s := newStore(testDir(t), c.now, 0)
			// Don't let writer queue pressure trigger an earlier inventory.
			s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
				return openHistoryWriter(ctx, s.dir, policy, testHost{}, unsettledLimit)
			}
			w := worker{store: s}
			require.True(t, w.prepare(stateFor(s.Begin(defaultPolicy()))))
			require.NotNil(t, w.writer)
			defer w.lease.UnlockAll()
			defer w.closeWriter()
			if tc.failSync {
				w.writer = &failInventoryAfterWrite{streamWriter: w.writer}
			}
			batch := make([]dns.Event, batchLimit)
			observed := c.afterWarmup()
			for i := range batch {
				batch[i] = transaction(observed, "limit.example")
			}
			// No checkpoint or follow-on message to force a flush.
			for left := unsettledLimit - 1; left > 0; left -= batchLimit {
				reply := w.applyRecord(&ownerRequest{kind: recordEvents, events: batch[:min(left, batchLimit)]})
				require.NoError(t, reply.err)
				require.Zero(t, reply.receipt.settled())
			}
			reply := w.applyRecord(&ownerRequest{kind: recordEvents, events: batch[:1]})
			require.NoError(t, reply.err)
			require.Equal(t, uint64(unsettledLimit), reply.receipt.settled())
			require.Empty(t, s.Proof())
			if tc.failSync {
				require.Equal(t, uint64(unsettledLimit), reply.receipt.Uncertain)
				require.Zero(t, reply.receipt.Ready)
			} else {
				require.Equal(t, uint64(unsettledLimit), reply.receipt.Synced)
				require.Equal(t, uint64(unsettledLimit), w.retained.Rows)
			}
			finish := w.applyRecord(&ownerRequest{kind: recordFinish})
			require.NoError(t, finish.err)
			require.Equal(t, reply.receipt, finish.receipt)
		})
	}
}

func TestRecordCreditSplitsBatchBeforeNextExposure(t *testing.T) {
	s := NewIsolated()
	s.session = 1
	r := s.Begin(defaultPolicy())
	parent, child := net.Pipe()
	defer parent.Close()
	defer child.Close()
	require.NoError(t, child.SetDeadline(time.Now().Add(4*time.Second)))
	// Supply an acknowledgment only when the test has inspected the whole
	// incoming frame. No checkpoint is available to trigger a normal flush.
	p := &pump{s: s}
	l := recordingLink{pump: p, conn: &recordSocket{ReadWriter: parent, session: 1}}
	peer := recordSocket{ReadWriter: child, session: 1}
	e := transaction(time.Now().UnixMicro(), "credit.example")
	var scratch [batchLimit]dns.Event
	accept := func(count int, synced uint64) {
		t.Helper()
		peer.seq++
		k, b, err := peer.receive()
		require.NoError(t, err)
		require.Equal(t, recordEvents, k)
		events, err := decodeEvents(b, &scratch)
		require.NoError(t, err)
		require.Len(t, events, count)
		require.NoError(t, peer.send(recordReceipt, encodeControl(recordingReceipt{Ready: 1, Synced: synced})))
	}
	dispatch := func(n int) <-chan error {
		p.pending = p.pending[:0]
		for range n {
			r.Record(e)
			p.pending = append(p.pending, <-s.queue)
		}
		done := make(chan error, 1)
		go func() { done <- l.dispatch(t.Context()) }()
		return done
	}
	for left := unsettledLimit - 1; left > 0; left -= batchLimit {
		n := min(left, batchLimit)
		done := dispatch(n)
		if peer.seq == 0 {
			// Only replacement sessions need a second prepare to install a new floor.
			peer.seq++
			kind, _, err := peer.receive()
			require.NoError(t, err)
			require.Equal(t, recordPrepare, kind)
			require.NoError(t, peer.send(recordReceipt, encodeControl(recordingReceipt{Ready: 1})))
		}
		accept(n, 0)
		require.NoError(t, <-done)
	}
	done := dispatch(batchLimit)
	accept(1, unsettledLimit)
	accept(batchLimit-1, unsettledLimit)
	require.NoError(t, <-done)
	c, _, _ := historySnapshot(s)
	require.Equal(t, uint64(unsettledLimit), c.synced)
	require.Equal(t, uint64(batchLimit-1), c.exposed)
	require.Zero(t, c.pending())
	require.Empty(t, s.Proof())

	// Stop precisely at the credit limit. No following event or checkpoint
	// should be needed to trigger settlement.
	for left := unsettledLimit - (batchLimit - 1); left > 0; left -= batchLimit {
		n := min(left, batchLimit)
		done = dispatch(n)
		synced := uint64(unsettledLimit)
		if left == n {
			synced += unsettledLimit
		}
		accept(n, synced)
		require.NoError(t, <-done)
	}
	c, _, _ = historySnapshot(s)
	require.Equal(t, uint64(2*unsettledLimit), c.synced)
	require.Zero(t, c.exposed)

	// Pressure can force a sync partway through the next batch. Only
	// events from that batch can still be outstanding after the receipt.
	done = dispatch(1)
	accept(1, 2*unsettledLimit)
	require.NoError(t, <-done)
	time.Sleep(time.Millisecond)
	start := time.Now()
	done = dispatch(2)
	accept(2, 2*unsettledLimit+2)
	require.NoError(t, <-done)
	c, _, _ = historySnapshot(s)
	require.Equal(t, uint64(1), c.exposed)
	require.False(t, c.since.Before(start))
}

func TestHistoryStopDuringRetry(t *testing.T) {
	for name, tc := range map[string]struct {
		launchFailure bool
		record        bool
		checkpoint    bool
	}{
		"missing log root":                  {},
		"missing log root with checkpoint":  {checkpoint: true},
		"missing log root with event":       {record: true},
		"missing helper":                    {launchFailure: true},
		"missing helper with pending event": {launchFailure: true, record: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewIsolated()
				LaunchTestOwner(t, s, serveIdle)
				if tc.launchFailure {
					s.launch = func(context.Context) (*companion, error) { return nil, os.ErrNotExist }
				} else {
					s.dir = filepath.Join(s.boot.State, "missing", Namespace, Owner)
					s.boot.Dir = s.dir
				}
				ctx, cancel := context.WithCancel(t.Context())
				go s.Run(ctx)
				synctest.Wait()
				if tc.checkpoint {
					s.Begin(defaultPolicy()).checkpointAt(time.Now().UnixMicro(), dns.Stats{})
					synctest.Wait()
				}
				if tc.record {
					s.Begin(defaultPolicy()).Record(transaction(time.Now().UnixMicro(), "queued.example"))
				}
				cancel()
				err := s.Finalize(t.Context())
				if tc.record {
					require.Error(t, err)
					c, _, _ := historySnapshot(s)
					require.Equal(t, uint64(1), c.rejected)
				} else {
					require.NoError(t, err)
				}
			})
		})
	}
}

func TestHistoryStopDrainsQueuedEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewIsolated()
		LaunchTestOwner(t, s, serveIdle)
		launch := s.launch
		resume := make(chan struct{})
		s.launch = func(ctx context.Context) (*companion, error) {
			<-resume
			return launch(ctx)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go s.Run(ctx)
		synctest.Wait()
		s.Begin(defaultPolicy()).Record(transaction(time.Now().UnixMicro(), "queued.example"))
		cancel()
		synctest.Wait()
		close(resume)
		require.NoError(t, s.Finalize(t.Context()))
		c, _, _ := historySnapshot(s)
		require.Equal(t, historyCounts{offered: 1, synced: 1}, c)
	})
}

func TestOffProbeRecoversBeforeFirstEnable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewIsolated()
		LaunchTestOwner(t, s, serveIdle)
		logs := filepath.Join(s.boot.State, "logs")
		s.dir = filepath.Join(logs, Namespace, Owner)
		s.boot.Dir = s.dir
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); _ = s.Finalize(t.Context()) }()
		go s.Run(ctx)
		synctest.Wait()
		_, id, ready := historySnapshot(s)
		require.False(t, ready)
		require.NoError(t, os.Mkdir(logs, 0750))
		r := s.Begin(defaultPolicy())
		r.Record(transaction(time.Now().UnixMicro(), "after-restore.example"))
		r.End()
		time.Sleep(2*retryInterval + time.Second)
		synctest.Wait()
		c, current, ready := historySnapshot(s)
		require.Equal(t, id, current)
		require.True(t, ready)
		require.Equal(t, uint64(1), c.synced)
		cancel()
		require.NoError(t, s.Finalize(t.Context()))
	})
}

func TestOffClockGuardsNextCaptureDuringLaunch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := NewIsolated()
		LaunchTestOwner(t, s, serveIdle)
		c := newClock()
		s.now = c.now
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); _ = s.Finalize(t.Context()) }()
		entered, resume := make(chan struct{}), make(chan struct{})
		launch := s.launch
		s.launch = func(ctx context.Context) (*companion, error) {
			close(entered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-resume:
			}
			return launch(ctx)
		}
		go s.Run(ctx)
		<-entered
		high := c.step(time.Minute)
		time.Sleep(workerTick + time.Second)
		c.step(-30 * time.Second)
		r := s.Begin(defaultPolicy())
		close(resume)
		r.checkpointAt(c.step(15*time.Second), dns.Stats{})
		synctest.Wait()
		r.checkpointAt(c.step(30*time.Second), dns.Stats{})
		synctest.Wait()
		p := s.Proof()
		require.True(t, p.covers(high+1, high+2))
		require.False(t, p.covers(high-2, high-1))
	})
}
