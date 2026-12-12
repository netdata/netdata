// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
)

const drainBudget = time.Second

type companion struct {
	record, query net.Conn
	wait          func() error
}

// All counts are per parent. Checkpoints never contribute to event totals.
type historyCounts struct {
	offered, full, missed                uint64
	exposed, synced, rejected, uncertain uint64
	since                                time.Time
}

func (c historyCounts) pending() uint64 {
	return c.offered - c.full - c.attempted()
}

func (c historyCounts) attempted() uint64 {
	return c.exposed + c.synced + c.rejected + c.uncertain
}

func (s *Store) invalidate() {
	s.gate.Lock()
	defer s.gate.Unlock()
	s.ready = false
	s.stage = "disconnected"
	s.proof = Proof{}
	s.counts.uncertain += s.counts.exposed
	s.counts.exposed = 0
	s.counts.since = time.Time{}
}

func (s *Store) supervise(log *logger.Logger) {
	defer close(s.done)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reported := make(chan struct{})
	go func() {
		defer close(reported)
		s.diagnostics(log, ctx.Done())
	}()
	stopped := make(chan error, 1)
	go func() { stopped <- (&pump{s: s}).restart(ctx) }()
	// Track wall time in the capture process even when no owner can run.
	tick := time.NewTicker(workerTick)
idle:
	for {
		select {
		case <-s.stop:
			break idle
		case <-tick.C:
			s.gate.Lock()
			if s.current.Load() == nil {
				s.sampleOff(s.now().UnixMicro())
			}
			s.gate.Unlock()
		}
	}
	tick.Stop()
	timer := time.NewTimer(drainBudget)
	defer timer.Stop()
	var drainErr error
	select {
	case drainErr = <-stopped:
	case <-timer.C:
		s.shutdownErr = context.DeadlineExceeded
	case s.shutdownErr = <-s.abort:
	}
	// No wait for kernel I/O, even when the child is still being reaped.
	s.gate.Lock()
	s.fenced = true
	s.ready = false
	s.proof = Proof{}
	c := &s.counts
	c.uncertain += c.exposed
	c.exposed = 0
	c.rejected += c.pending()
	s.gate.Unlock()
	cancel()

	// The fence can account for the first loss. Give diagnostics the rest
	// of the same shutdown budget, even if the writer returned an error.
	if s.shutdownErr == nil {
		select {
		case <-reported:
		case <-timer.C:
			s.shutdownErr = context.DeadlineExceeded
		case s.shutdownErr = <-s.abort:
		}
		s.shutdownErr = errors.Join(drainErr, s.shutdownErr)
	}
}

func (p *pump) restart(ctx context.Context) error {
	s := p.s
	delay := time.Second
	for {
		s.gate.Lock()
		if s.closed {
			pending := s.counts.pending()
			s.gate.Unlock()
			if pending != 0 {
				return errors.New("DNS history stopped with pending events")
			}
			return nil
		}
		s.session++
		s.stage = "launch"
		id := s.session
		s.gate.Unlock()
		start := time.Now()
		err := p.session(ctx, id)
		select {
		case <-s.stop:
			return err
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if time.Since(start) >= time.Minute {
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.stop:
			// The prior attempt has ended. Check for pending work at the loop head.
			continue
		case <-time.After(delay):
		}
		delay = min(30*time.Second, delay*2)
	}
}

func (p *pump) session(parent context.Context, id uint64) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	child, err := p.s.launch(ctx)
	if err != nil {
		return err
	}
	closeLinks := func() { _ = child.record.Close(); _ = child.query.Close() }
	stopClose := context.AfterFunc(ctx, closeLinks)
	defer stopClose()
	defer closeLinks()
	exited := make(chan error, 1)
	go func() {
		err := child.wait()
		exited <- err
		// During shutdown the last receipt can still be buffered after a clean
		// exit. Let the recording reader consume it or see EOF on its own.
		select {
		case <-p.s.stop:
		default:
			cancel()
		}
	}()
	p.s.gate.Lock()
	p.s.stage = "handshake"
	p.s.gate.Unlock()
	l := recordingLink{
		pump:     p,
		conn:     &recordSocket{ReadWriter: child.record, session: id},
		needsCut: id > 1,
	}
	_ = child.record.SetDeadline(time.Now().Add(openBudget))
	err = l.hello()
	if err == nil {
		_ = child.record.SetDeadline(time.Time{})
		p.s.gate.Lock()
		p.s.stage = "inventory"
		p.s.gate.Unlock()
		queriesDone := make(chan struct{})
		go func() {
			defer close(queriesDone)
			_ = p.s.connectQueries(ctx, child.query, id)
			if parent.Err() == nil {
				select {
				case <-p.s.stop:
				default:
					cancel()
				}
			}
		}()
		err = l.run(ctx)
		p.s.invalidate()
		if err != nil {
			cancel()
		}
		// On clean shutdown leave the child alive to close and sync its journal.
		exitErr := <-exited
		<-queriesDone
		return errors.Join(err, exitErr)
	}
	cancel()
	<-exited
	return err
}

// Sample aggregates off the producer and transport paths. Never put records,
// request contents, paths or helper stderr into the plugin's diagnostics.
func (s *Store) diagnostics(log *logger.Logger, stop <-chan struct{}) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var last historyCounts
	var degraded bool
	var lastSession uint64
	var lastReport time.Time
	var pendingSince time.Time
	var lastAttempted uint64
	for {
		stopping := false
		select {
		case <-stop:
			stopping = true
		case <-ticker.C:
		}
		s.gate.Lock()
		c, ready, session, stage := s.counts, s.ready, s.session, s.stage
		depth := len(s.queue)
		s.gate.Unlock()
		// The first open can stall before a single batch is exposed. Track
		// a lower bound on that wait here, without timing every admission.
		attempted := c.attempted()
		if c.pending() == 0 {
			pendingSince = time.Time{}
		} else if pendingSince.IsZero() || attempted != lastAttempted {
			pendingSince = time.Now()
		}
		lastAttempted = attempted
		since := c.since
		if since.IsZero() {
			since = pendingSince
		}
		age := time.Duration(0)
		if !since.IsZero() {
			age = time.Since(since).Round(time.Second)
		}
		lost := c.full != last.full || c.rejected != last.rejected || c.uncertain != last.uncertain || c.missed != last.missed
		restarted := session > 1 && session != lastSession
		// The DNS collector permits up to 20 seconds between checkpoints.
		// Leave one sampling tick of slack before calling normal batching a stall.
		stalled := !ready || age >= 25*time.Second
		due := lastReport.IsZero() || time.Since(lastReport) >= time.Minute
		if (stopping && lost) || (!stopping && due && (lost || restarted || stalled)) {
			log.Warningf("DNS history ready=%t session=%d stage=%s queue=%d pending=%d exposed=%d unconfirmed_age=%s synced=%d queue_rejected=%d missed_checkpoints=%d unsubmitted=%d uncertain=%d", ready, session, stage, depth, c.pending(), c.exposed, age, c.synced, c.full, c.missed, c.rejected, c.uncertain)
			lastReport = time.Now()
			last = c
			lastSession = session
		} else if !stopping && !stalled && degraded {
			log.Infof("DNS history resumed session=%d", session)
		}
		if stopping {
			return
		}
		degraded = stalled
	}
}
