// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/buildinfo"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/framework/filelock"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

// The supervisor never stats the stream. Bootstrap supplies exactly the path
// and identity inputs that nd-run intentionally removes from the environment.
type bootstrap struct {
	Version    string
	Dir, State string
	Host       eventjournal.HostConfig
	UID, GID   int
}

type ownerRequest struct {
	kind   uint8
	state  recordingState
	mark   recordingMark
	events []dns.Event
	reply  chan ownerReply
}

type ownerReply struct {
	receipt recordingReceipt
	err     error
}

// applyRecord is called only by the journal worker, between queries and
// retention checks. The socket goroutine waits before reusing its event buffer.
func (w *worker) applyRecord(r *ownerRequest) ownerReply {
	s := w.store
	switch r.kind {
	case recordPrepare:
		if !w.prepare(r.state) {
			return ownerReply{err: errProtocol}
		}
	case recordEvents:
		if !w.run.recording() || w.pending+uint64(len(r.events)) > unsettledLimit {
			return ownerReply{err: errProtocol}
		}
		for _, e := range r.events {
			if !w.write(e) {
				w.receipt.Rejected++
			}
		}
		// Settle at the limit even if no checkpoint or later event arrives.
		if w.pending == unsettledLimit {
			w.refresh()
		}
	case recordCheckpoint:
		if !w.run.recording() {
			return ownerReply{err: errProtocol}
		}
		m := r.mark
		p := checkpoint{at: m.At, verifiedThrough: m.Through, revision: m.Revision,
			gap: captureGap{clockFrom: m.ClockFrom, clockThrough: m.ClockThrough,
				firstRejectedDeadline: m.FirstRejected, recoverAt: m.Recover}}
		switch m.Loss {
		case 0:
		case 1:
			p.gap.reason = ReasonKnownLoss
		case 2:
			p.gap.reason = ReasonCaptureLossTail
		default:
			return ownerReply{err: errProtocol}
		}
		s.gate.Lock()
		w.run.revision = p.revision
		w.run.wallHigh = max(w.run.wallHigh, p.at)
		s.gate.Unlock()
		w.checkpoint(p)
	case recordFinish:
		if err := w.refresh(); err != nil {
			return ownerReply{err: err}
		}
	default:
		return ownerReply{err: errProtocol}
	}
	s.gate.Lock()
	s.ready = w.available()
	a := w.receipt
	a.Ready = flag(s.ready)
	if s.ready {
		p := s.proofLocked()
		a.Generation, a.Revision, a.Epoch = p.generation, p.revision, p.epoch
		a.After, a.Before = p.after, p.before
	}
	s.gate.Unlock()
	return ownerReply{receipt: a}
}

func (w *worker) prepare(st recordingState) bool {
	s := w.store
	if st.Startup > 1 || (st.Generation != 0 && (!finitePolicy(st.Policy) || st.Start <= 0 || st.Safe < st.Start)) {
		return false
	}
	next := w.run
	if st.Generation == 0 {
		next = nil
	} else if next == nil || next.generation != st.Generation {
		next = &Run{store: s, generation: st.Generation, start: st.Start, safeAfter: st.Safe, policy: st.Policy, startup: st.Startup != 0}
	} else if next.policy != st.Policy || next.start != st.Start || next.startup != (st.Startup != 0) {
		return false
	}
	if next != w.run || w.policy != st.Policy {
		w.refresh() // settle even a final event followed by a stop with unchanged policy
	}
	s.gate.Lock()
	if next != w.run {
		s.proof = Proof{}
	}
	if next != nil {
		next.wallHigh = max(next.wallHigh, st.High)
	} else {
		s.wallHigh = max(s.wallHigh, st.High)
		s.offSince = st.Off
	}
	s.current.Store(next)
	s.policy = st.Policy
	s.gate.Unlock()
	if next != w.run {
		w.transition(next)
	}
	if next != nil && st.Safe > w.safeAfter {
		w.breakWindow(ReasonNoCheckpoint, w.lastAt, st.Safe)
	}
	w.setPolicy(st.Policy)
	w.ensureWriter(next != nil || finitePolicy(st.Policy))
	return true
}

func (s *Store) serveRecords(c *recordSocket) error {
	var events [batchLimit]dns.Event
	request := ownerRequest{reply: make(chan ownerReply, 1)}
	for {
		c.seq++
		kind, data, err := c.receive()
		if err != nil {
			return err
		}
		request.kind = kind
		switch kind {
		case recordPrepare:
			if !decodeControl(data, &request.state) {
				return errProtocol
			}
		case recordEvents:
			request.events, err = decodeEvents(data, &events)
			if err != nil {
				return err
			}
		case recordCheckpoint:
			if !decodeControl(data, &request.mark) || request.mark.Through > request.mark.At {
				return errProtocol
			}
		case recordFinish:
			if len(data) != 0 {
				return errProtocol
			}
		default:
			return errProtocol
		}
		s.incoming <- &request
		result := <-request.reply
		if result.err != nil {
			return result.err
		}
		if err = c.send(recordReceipt, encodeControl(result.receipt)); err != nil {
			return err
		}
		if kind == recordFinish {
			return nil
		}
	}
}

var errOwnerBusy = errors.New("DNS history already owned")

type QueryServer func(context.Context, net.Conn, uint64, *Store) error

func serveOwner(record, query net.Conn, serve QueryServer, checkIdentity func(bootstrap) bool) error {
	c := &recordSocket{ReadWriter: record}
	kind, data, err := c.receive()
	if err != nil {
		return err
	}
	var b bootstrap
	if kind != recordHello || len(data) > 32<<10 || json.Unmarshal(data, &b) != nil ||
		b.Version != buildinfo.Version || !filepath.IsAbs(b.State) || !filepath.IsAbs(b.Dir) ||
		filepath.Base(b.Dir) != Owner || filepath.Base(filepath.Dir(b.Dir)) != Namespace || !checkIdentity(b) {
		return errProtocol
	}
	// Retain this lock until both lanes have finished, even if a mapped search
	// outlives the writer. It must precede every operation on the log volume.
	lease := filelock.New(b.State)
	ok, err := lease.Lock("ebpf-dns-history-helper")
	if err != nil {
		return err
	}
	if !ok {
		_ = c.send(recordHello, []byte{1})
		return errOwnerBusy
	}
	defer lease.UnlockAll()
	if err = c.send(recordHello, nil); err != nil {
		return err
	}
	s := newStore(b.Dir, time.Now, 0)
	s.bindHost(func() eventjournal.HostConfig { return b.Host })
	s.incoming = make(chan *ownerRequest)
	s.session = c.session
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queriesDone := make(chan struct{})
	go func() {
		defer close(queriesDone)
		_ = serve(ctx, query, c.session, s)
		_ = record.Close()
	}()
	go s.work()
	err = s.serveRecords(c)
	cancel()
	_ = query.Close()
	close(s.stop)
	<-s.done
	<-queriesDone
	return errors.Join(err, s.shutdownErr)
}
