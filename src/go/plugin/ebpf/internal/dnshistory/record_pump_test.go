// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func serveIdle(ctx context.Context, c net.Conn, id uint64, s *Store) error {
	return s.ServeQueries(ctx, c, id, nil)
}

func historySnapshot(s *Store) (historyCounts, uint64, bool) {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.counts, s.session, s.ready && s.queriesRemote != nil
}

func TestRecordWireBounds(t *testing.T) {
	var scratch [batchLimit]dns.Event
	e := transaction(time.Now().UnixMicro(), strings.Repeat("x", maxDomain))
	e.AnswerCount = 2
	e.Truncated = true
	e.Protocol = 6
	e.IPVersion = 6
	one := appendEvent(nil, e)
	all := bytes.Repeat(one, batchLimit)
	require.Less(t, len(all), recordLimit)
	events, err := decodeEvents(all, &scratch)
	require.NoError(t, err)
	require.Len(t, events, batchLimit)
	assert.Equal(t, e, events[batchLimit-1])
	for _, bad := range [][]byte{nil, one[:77], one[:len(one)-1], append(all, one...), appendEvent(nil, transaction(1, e.Domain+"x"))} {
		_, err = decodeEvents(bad, &scratch)
		require.ErrorIs(t, err, errProtocol)
	}
	h := recordHeader{Magic: recordMagic, Kind: recordEvents, Session: 1, Sequence: 1}
	for _, edit := range []func(*recordHeader){
		func(h *recordHeader) { h.Size = recordLimit + 1 }, func(h *recordHeader) { h.Session++ },
		func(h *recordHeader) { h.Magic++ }, func(h *recordHeader) { h.Sequence-- },
	} {
		bad := h
		edit(&bad)
		c := recordSocket{ReadWriter: bytes.NewBuffer(encodeControl(bad)), session: 1, seq: 1}
		_, _, err = c.receive()
		require.ErrorIs(t, err, errProtocol)
		assert.Empty(t, c.buf)
	}
	// Version one used a separate flush request and a different checkpoint layout.
	legacy := recordHeader{Magic: 0x444e5301, Kind: recordHello, Session: 1}
	receiver := recordSocket{ReadWriter: bytes.NewBuffer(encodeControl(legacy))}
	_, _, err = receiver.receive()
	assert.ErrorIs(t, err, errProtocol)
	assert.False(t, (recordingReceipt{}).valid(recordingReceipt{}, unsettledLimit))
	prev := recordingReceipt{Synced: 2}
	assert.False(t, (recordingReceipt{Synced: 1}).valid(prev, 4))
	assert.False(t, (recordingReceipt{Synced: 3, Uncertain: 2}).valid(prev, 4))
	assert.False(t, (recordingReceipt{Synced: 3, Rejected: ^uint64(0)}).valid(prev, 4))
}

func TestFirstEventAndImmediateStop(t *testing.T) {
	s := NewIsolated()
	LaunchTestOwner(t, s, serveIdle)
	// Delay the actual launch until both the first event and the off transition
	// precede the pump's initial snapshot. No later checkpoint can rescue it.
	resume := make(chan struct{})
	launch := s.launch
	s.launch = func(ctx context.Context) (*companion, error) {
		select {
		case <-resume:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return launch(ctx)
	}
	stop := startStore(t, s)
	r := s.Begin(defaultPolicy())
	r.Record(transaction(time.Now().UnixMicro(), "first.example"))
	r.End()
	close(resume)
	require.Eventually(t, func() bool { c, _, _ := historySnapshot(s); return c.synced == 1 }, 4*time.Second, 10*time.Millisecond)
	stop()
	c, _, _ := historySnapshot(s)
	assert.Equal(t, uint64(1), c.offered)
	assert.Zero(t, c.pending())
	assert.Zero(t, c.uncertain)
	assert.Zero(t, c.rejected)
}

type loseSyncReceipt struct{ net.Conn }

func (c loseSyncReceipt) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	var ack recordingReceipt
	if n == binary.Size(ack) && decodeControl(b[:n], &ack) && ack.Synced > 0 {
		return 0, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestLostReceiptNoReplayOrProofReuse(t *testing.T) {
	s := NewIsolated()
	LaunchTestOwner(t, s, serveIdle)
	c := newClock()
	s.now = c.now
	launch := s.launch
	s.launch = func(ctx context.Context) (*companion, error) {
		p, err := launch(ctx)
		if s.session == 1 {
			p.record = loseSyncReceipt{p.record}
		}
		return p, err
	}
	stop := startStore(t, s)
	r := s.Begin(defaultPolicy())
	r.Record(transaction(c.afterWarmup(), "uncertain.example"))
	end := c.step(time.Second)
	r.checkpointAt(end, dns.Stats{})
	require.Eventually(t, func() bool { x, _, _ := historySnapshot(s); return x.uncertain == 1 }, 3*time.Second, 5*time.Millisecond)
	assert.Empty(t, s.Proof())
	// These checkpoints have the same event count as the clean one below.
	// They were admitted before the new owner was ready.
	r.checkpointAt(c.step(time.Second), dns.Stats{})
	r.checkpointAt(c.step(time.Second), dns.Stats{})
	require.Eventually(t, func() bool { _, id, ready := historySnapshot(s); return id == 2 && ready }, 5*time.Second, 5*time.Millisecond)
	assert.Empty(t, s.Proof())
	fresh := c.step(7 * time.Second)
	r.Record(transaction(fresh, "fresh.example"))
	r.checkpointAt(c.step(time.Second), dns.Stats{})
	require.Eventually(t, func() bool { return s.Proof().covers(fresh, fresh+1) }, 4*time.Second, 5*time.Millisecond)
	assert.False(t, s.Proof().covers(end-1, end))
	stop()
	x, _, _ := historySnapshot(s)
	assert.Equal(t, uint64(1), x.uncertain)
	assert.Equal(t, uint64(1), x.synced)
	// Reopen the actual stream to distinguish no replay from an accounting bug.
	local := newStore(s.Dir(), c.now, 8)
	local.bindHost(func() eventjournal.HostConfig { return s.boot.Host })
	startStore(t, local)
	retained := local.Coverage(t.Context(), end-1, fresh+1).Retained
	require.NotNil(t, retained)
	assert.Equal(t, uint64(2), retained.Rows)
}

func TestHistoryFinalizeAbortReason(t *testing.T) {
	for name, want := range map[string]error{
		"drain deadline":  context.DeadlineExceeded,
		"caller canceled": context.Canceled,
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := NewIsolated()
				s.launch = func(ctx context.Context) (*companion, error) {
					<-ctx.Done()
					return nil, ctx.Err()
				}
				ctx, stop := context.WithCancel(t.Context())
				go s.Run(ctx)
				synctest.Wait()
				stop()
				synctest.Wait()

				budget, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
				defer cancel()
				if want == context.Canceled {
					cancel()
				}
				require.ErrorIs(t, s.Finalize(budget), want)
				if want == context.DeadlineExceeded {
					require.NoError(t, budget.Err(), "the drain must leave time for process shutdown")
				}
				require.ErrorIs(t, s.Finalize(t.Context()), want)
			})
		})
	}
}

func TestHistoryStallBoundsAndNoFinalizer(t *testing.T) {
	s := NewIsolated()
	entered := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	s.launch = func(context.Context) (*companion, error) {
		close(entered)
		<-release
		return nil, errors.New("launcher stalled")
	}
	ctx, cancel := context.WithCancel(t.Context())
	go s.Run(ctx)
	<-entered
	r := s.Begin(defaultPolicy())
	for i := range queueCapacity + 17 {
		r.Record(transaction(time.Now().UnixMicro()+int64(i), "blocked.example"))
	}
	r.checkpointAt(time.Now().UnixMicro(), dns.Stats{})
	cancel()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not bound shutdown without a finalizer")
	}
	x, _, _ := historySnapshot(s)
	assert.Equal(t, uint64(queueCapacity), x.rejected)
	assert.Equal(t, uint64(17), x.full)
	assert.Equal(t, uint64(1), x.missed)
	assert.Zero(t, x.pending())
	assert.Zero(t, x.uncertain)
	assert.ErrorIs(t, s.shutdownErr, context.DeadlineExceeded)
}
