// SPDX-License-Identifier: GPL-3.0-or-later

// Package workload shares the protected app and cgroup classifiers across
// scoped eBPF jobs. Each job verifies the publisher with its own kernel reader.
package workload

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
)

type Reader interface {
	Drain() (native.Batch, error)
	SetWitnessReader(native.ProcReader) error
}

// Service owns the classifier sockets for as long as any scoped job is active.
type Service struct {
	mu   sync.Mutex
	feed *sharedFeed
	open func(context.Context, func(classification), func(string, ...any)) (func(), error)
}

func New() *Service {
	return &Service{open: openScopeFeed}
}

type readerEnrollment struct {
	message classification
	waiting map[*Subscription]struct{}
	latest  *appClassification
	retry   bool
	ready   bool
}

type appClassification struct {
	message     classification
	previousEnd uint64
	number      uint64
}

type sharedFeed struct {
	mu          sync.Mutex
	subscribers map[*Subscription]uint64
	close       func()

	enrollment  *readerEnrollment
	cgroups     cgroupHistory
	appScan     uint64
	appBoundary uint64
}

type Subscription struct {
	service *Service
	feed    *sharedFeed
	ctx     context.Context
	updates chan struct{}
	runtime scopedRuntime

	enrollment      *readerEnrollment
	cgroupsInitial  *classification
	cgroupsCursor   uint64
	appScan         uint64
	skipUntil       uint64
	retryEnrollment bool
}

// Subscribe registers a live reader. The job starts Run after publishing its
// own readiness and closes the reader after Run returns.
func (s *Service) Subscribe(ctx context.Context, reader Reader, warn func(string, ...any), job string) (*Subscription, error) {
	return s.subscribe(ctx, reader, nil, warn, job)
}

// SubscribeVFS shares classification with the event-based jobs. VFS reads
// scoped activity from cumulative maps and uses the ring for proc witnesses.
func (s *Service) SubscribeVFS(ctx context.Context, reader vfsCounterReader, warn func(string, ...any)) (*Subscription, error) {
	return s.subscribe(ctx, nil, newVFSScopes(reader), warn, "vfs")
}

func (s *Service) subscribe(ctx context.Context, reader Reader, vfs *vfsScopes, warn func(string, ...any), job string) (*Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.feed == nil {
		f := &sharedFeed{subscribers: make(map[*Subscription]uint64)}
		closeFeed, err := s.open(context.Background(), f.publish, logger.New().With("component", "ebpf/workload").Warningf)
		if err != nil {
			return nil, err
		}
		f.close = closeFeed
		s.feed = f
	}
	f := s.feed
	sub := &Subscription{
		service: s,
		feed:    f,
		ctx:     ctx,
		updates: make(chan struct{}, 1),
		runtime: scopedRuntime{
			reader: reader,
			vfs:    vfs,
			counts: newScopedCounts(),
			warn:   warn,
			job:    job,
		},
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	sub.cgroupsCursor = f.cgroups.sequence
	sub.cgroupsInitial = f.cgroups.latest
	f.subscribers[sub] = sub.cgroupsCursor
	sub.appScan = f.appScan
	f.pruneCgroupHistory()
	if e := f.enrollment; e != nil && !e.ready {
		e.waiting[sub] = struct{}{}
	}
	return sub, nil
}

func (s *Subscription) remove() {
	s.service.mu.Lock()
	defer s.service.mu.Unlock()
	f := s.feed
	f.mu.Lock()
	delete(f.subscribers, s)
	f.pruneCgroupHistory()
	if e := f.enrollment; e != nil {
		delete(e.waiting, s)
		e.retryIfNeeded()
	}
	empty := len(f.subscribers) == 0
	f.mu.Unlock()
	if empty {
		f.close()
		s.service.feed = nil
	}
}

func (f *sharedFeed) publish(m classification) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case m.role == "cgroups":
		f.cgroups.publish(m)
	case m.closed:
		if f.enrollment != nil {
			clear(f.enrollment.waiting)
		}
		f.enrollment = nil
		f.appBoundary = f.appScan
	case m.readerTID != 0:
		e := &readerEnrollment{
			message: m,
			waiting: make(map[*Subscription]struct{}, len(f.subscribers)),
		}
		for s := range f.subscribers {
			e.waiting[s] = struct{}{}
		}
		f.enrollment = e
		f.appBoundary = f.appScan
	case f.enrollment != nil:
		f.appScan++
		scan := &appClassification{
			message: m,
			number:  f.appScan,
		}
		if previous := f.enrollment.latest; previous != nil {
			scan.previousEnd = previous.message.end
		}
		f.enrollment.latest = scan
	}
	for s := range f.subscribers {
		// Each publisher sends complete snapshots. A slow reader can miss a
		// snapshot without delaying delivery to another job or to the publisher.
		select {
		case s.updates <- struct{}{}:
		default:
		}
	}
}

func (e *readerEnrollment) retryIfNeeded() {
	if !e.ready && e.retry && len(e.waiting) == 0 {
		e.message.retry()
		e.retry = false
	}
}

func (f *sharedFeed) armed(s *Subscription, e *readerEnrollment, err error) uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.enrollment != e {
		return 0
	}
	delete(e.waiting, s)
	if e.ready {
		// The publisher may already be between the two stat reads for a PID.
		// Start at the scan after the next completion on this connection.
		return f.appScan + 1
	}
	if err == nil {
		if err = e.message.ready(); err == nil {
			e.ready = true
			clear(e.waiting)
			return f.appScan
		}
	}
	// All-unsupported readers leave ordinary apps collection running. An
	// available reader joining later can still acknowledge this connection.
	if !errors.Is(err, errors.ErrUnsupported) {
		e.retry = true
	}
	e.retryIfNeeded()
	return f.appScan
}

func (s *Subscription) update() {
	if s.ctx.Err() != nil {
		return
	}
	f := s.feed
	f.mu.Lock()
	e := f.enrollment
	var current, final *appClassification
	if e != nil {
		current = e.latest
	}
	if s.enrollment != nil && s.enrollment != e {
		final = s.enrollment.latest
	}
	appScan, appBoundary, cgroups := f.appScan, f.appBoundary, f.cgroups
	f.mu.Unlock()

	if oldest := cgroups.oldestCursor(); s.cgroupsCursor < oldest {
		s.runtime.invalidateCgroups(oldest - s.cgroupsCursor)
		s.cgroupsCursor, s.cgroupsInitial = oldest, nil
	}
	changed := e != s.enrollment
	if final != nil && final.number > s.appScan {
		// Each reader's enrollment keeps its own last complete scan even
		// if several replacement publishers have since published scans.
		s.applyScan(final)
	}
	if appBoundary > s.appScan {
		// The job may have missed entire intervening enrollments. Clear
		// the unverified observations across those scans.
		s.runtime.invalidateApps(appBoundary - s.appScan)
		s.appScan = appBoundary
	}
	if changed {
		s.enrollment, s.skipUntil = e, 0
		s.retryEnrollment = false
	}
	switch {
	case e == nil && changed:
		s.runtime.setWitnessReader(s.ctx, native.ProcReader{})
	case e != nil && (changed || (s.retryEnrollment && appScan > s.appScan)):
		err := s.runtime.setWitnessReader(s.ctx, native.ProcReader{
			PIDNamespace: e.message.readerPIDNS,
			TID:          e.message.readerTID,
		})
		if s.ctx.Err() == nil {
			// A temporary failure is local once the publisher has a healthy
			// reader. Retry with the next scan without forcing a reconnect.
			s.retryEnrollment = err != nil && !errors.Is(err, errors.ErrUnsupported)
			s.skipUntil = max(appScan, f.armed(s, e, err))
		}
	}
	if current != nil && current.number > s.appScan {
		s.applyScan(current)
	}
	s.applyCgroups(cgroups)
}

func (s *Subscription) applyScan(scan *appClassification) {
	s.runtime.applyApps(s.ctx, scan, scan.number-s.appScan-1, scan.number <= s.skipUntil)
	s.appScan = scan.number
}

func (s *Subscription) Run() error {
	defer s.remove()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	s.update()
	for s.ctx.Err() == nil {
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-s.updates:
			s.update()
		case <-ticker.C:
			s.runtime.drainAvailable()
		}
	}
	return s.ctx.Err()
}
