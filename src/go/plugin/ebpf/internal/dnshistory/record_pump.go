// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/pkg/pluginconfig"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// pump owns the FIFO consumer across sessions. Items removed from the FIFO
// but not exposed yet stay here, in order, even when preparation fails.
type pump struct {
	s       *Store
	pending []message
	payload []byte
}

type recordingLink struct {
	*pump
	conn      *recordSocket
	attempted uint64
	batchAt   time.Time
	ack       recordingReceipt
	prepared  *Run
	needsCut  bool
	floor     int64
	cut       uint64
}

func defaultBootstrap(dir string) bootstrap {
	return bootstrap{Version: buildinfo.Version, Dir: dir, State: pluginconfig.StateDir(),
		Host: eventjournal.DefaultHostConfig(), UID: os.Geteuid(), GID: os.Getegid()}
}

func (l *recordingLink) hello() error {
	data, err := json.Marshal(l.s.boot)
	if err != nil {
		return err
	}
	if err = l.conn.send(recordHello, data); err != nil {
		return err
	}
	k, data, err := l.conn.receive()
	if err != nil {
		return err
	}
	if k == recordHello && len(data) == 1 && data[0] == 1 {
		l.s.gate.Lock()
		l.s.stage = "owner_busy"
		l.s.gate.Unlock()
		return errOwnerBusy
	}
	if k != recordHello || len(data) != 0 {
		return errProtocol
	}
	return nil
}

func (l *recordingLink) exchange(kind uint8, data []byte) error {
	c := l.conn
	c.seq++
	if err := c.send(kind, data); err != nil {
		return err
	}
	k, b, err := c.receive()
	if err != nil {
		return err
	}
	var a recordingReceipt
	if k != recordReceipt || !decodeControl(b, &a) || !a.valid(l.ack, l.attempted) {
		return errProtocol
	}
	if kind == recordFinish && a.settled() != l.attempted {
		return errProtocol
	}
	s := l.s
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.fenced || s.session != c.session {
		return context.Canceled
	}
	counts := &s.counts
	counts.synced += a.Synced - l.ack.Synced
	counts.rejected += a.Rejected - l.ack.Rejected
	counts.uncertain += a.Uncertain - l.ack.Uncertain
	counts.exposed = l.attempted - a.settled()
	if counts.exposed == 0 {
		counts.since = time.Time{}
	} else if a.Synced > l.ack.Synced || a.Uncertain > l.ack.Uncertain {
		// A pressure sync settles all older batches. A simple rejection
		// does not, so it must not reset the oldest outstanding age.
		counts.since = l.batchAt
	}
	l.ack = a
	s.ready = a.Ready != 0 && !l.needsCut
	if s.ready {
		s.stage = "serving"
	} else {
		s.stage = "inventory"
	}
	s.proof = Proof{}
	if r := s.current.Load(); s.ready && r.recording() && a.Generation == r.generation && a.Revision == r.revision && a.After >= max(l.floor, r.safeAfter) {
		s.proof = Proof{generation: a.Generation, revision: a.Revision, epoch: a.Epoch, after: a.After, before: a.Before}
	}
	return nil
}

func stateFor(r *Run) recordingState {
	return recordingState{Generation: r.generation, Start: r.start, Safe: r.safeAfter, High: r.start, Policy: r.policy, Startup: flag(r.startup)}
}

func (l *recordingLink) prepare(ctx context.Context, r *Run, st recordingState) error {
	for {
		if r != nil {
			st.Safe = max(st.Safe, l.floor)
		}
		if err := l.exchange(recordPrepare, encodeControl(st)); err != nil {
			return err
		}
		if l.ack.Ready == 0 {
			// Only queued events require a ready writer during shutdown.
			// Finish settles outstanding writes even without a checkpoint.
			var stop <-chan struct{}
			if len(l.pending) == 0 || l.pending[0].checkpoint != nil {
				stop = l.s.stop
			}
			select {
			case <-stop:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(retryInterval):
			}
			continue
		}
		if l.needsCut {
			// Capture can continue across replacement. Exclude every checkpoint
			// admitted before the new owner was ready, even on an otherwise quiet run.
			s := l.s
			s.gate.Lock()
			l.cut = s.admitted
			high := s.wallHigh
			if active := s.current.Load(); active != nil {
				high = max(high, active.highWater())
			}
			l.floor = max(afterQueryDeadline(s.now().UnixMicro()), afterUsec(high), s.captureRecoverAt)
			s.gate.Unlock()
			l.needsCut = false
			// Install the readiness floor in the owner before releasing dispatch.
			continue
		}
		l.prepared = r
		return nil
	}
}

func (l *recordingLink) mark(m message) error {
	p := m.checkpoint
	v := recordingMark{At: p.at, Through: p.verifiedThrough, Revision: p.revision,
		ClockFrom: p.gap.clockFrom, ClockThrough: p.gap.clockThrough,
		FirstRejected: p.gap.firstRejectedDeadline, Recover: p.gap.recoverAt}
	if m.admitted <= l.cut {
		v.Through = 0
	}
	switch p.gap.reason {
	case ReasonKnownLoss:
		v.Loss = 1
	case ReasonCaptureLossTail:
		v.Loss = 2
	}
	return l.exchange(recordCheckpoint, encodeControl(v))
}

func (l *recordingLink) dispatch(ctx context.Context) error {
	for len(l.pending) > 0 {
		m := l.pending[0]
		if l.prepared != m.run || l.ack.Ready == 0 {
			if err := l.prepare(ctx, m.run, stateFor(m.run)); err != nil {
				return err
			}
		}
		if m.checkpoint != nil {
			if l.ack.Ready != 0 {
				if err := l.mark(m); err != nil {
					return err
				}
			}
			l.pending = l.pending[1:]
			continue
		}
		credit := unsettledLimit - (l.attempted - l.ack.settled())
		l.payload = l.payload[:0]
		n := 0
		for _, item := range l.pending {
			if item.run != m.run || item.checkpoint != nil || uint64(n) == credit {
				break
			}
			if len(item.event.Domain) > maxDomain {
				return errProtocol
			}
			l.payload = appendEvent(l.payload, item.event)
			n++
		}
		// From here on a partial write can leave a durable prefix. Never replay.
		s := l.s
		s.gate.Lock()
		if s.fenced {
			s.gate.Unlock()
			return context.Canceled
		}
		l.batchAt = time.Now()
		if s.counts.exposed == 0 {
			s.counts.since = l.batchAt
		}
		s.counts.exposed += uint64(n)
		l.attempted += uint64(n)
		s.gate.Unlock()
		l.pending = l.pending[n:]
		if err := l.exchange(recordEvents, l.payload); err != nil {
			return err
		}
	}
	return nil
}

func (l *recordingLink) run(ctx context.Context) error {
	s := l.s
	var buf [batchLimit]message
	// Keep the backing array with the pump on interrupted sends.
	if len(l.pending) > 0 {
		if err := l.dispatch(ctx); err != nil {
			return err
		}
	}
	reconcile := true
	for {
		l.pending = buf[:0]
		if !reconcile {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-s.stop:
				reconcile = true
			case <-s.changed:
				reconcile = true
			case m := <-s.queue:
				l.pending = append(l.pending, m)
				if m.checkpoint == nil && len(s.queue) < 32 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-s.stop:
						reconcile = true
					case <-s.changed:
						reconcile = true
					case <-time.After(20 * time.Millisecond):
					}
				}
			}
		}
		var desired *Run
		var state recordingState
		var stop bool
		n := min(len(s.queue), batchLimit-len(l.pending))
		if reconcile {
			// Snapshot the desired state and the exact prefix preceding it together.
			s.gate.Lock()
			n, desired, stop = len(s.queue), s.current.Load(), s.closed
			if desired == nil {
				s.sampleOff(s.now().UnixMicro())
				state = recordingState{Off: s.offSince, High: s.wallHigh, Policy: s.policy}
			} else {
				state = stateFor(desired)
				state.High = desired.highWater()
			}
			s.gate.Unlock()
		}
		for n > 0 || len(l.pending) > 0 {
			for n > 0 && len(l.pending) < batchLimit {
				l.pending = append(l.pending, <-s.queue)
				n--
			}
			if err := l.dispatch(ctx); err != nil {
				return err
			}
			l.pending = buf[:0]
		}
		if reconcile {
			if stop {
				// Finish flushes the current writer. No need to open a new one.
				return l.exchange(recordFinish, nil)
			}
			if err := l.prepare(ctx, desired, state); err != nil {
				return err
			}
			reconcile = false
		}
	}
}
