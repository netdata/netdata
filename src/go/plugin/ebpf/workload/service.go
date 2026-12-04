// SPDX-License-Identifier: GPL-3.0-or-later

// Package workload shares the protected app and cgroup classifiers across
// scoped eBPF jobs. Each job verifies the publisher with its own kernel reader.
package workload

import (
	"context"
	"errors"
	"sync"
	"time"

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
	retry   bool
	ready   bool
}

type appClassification struct {
	message     classification
	enrollment  *readerEnrollment
	previousEnd uint64
	number      uint64
}

// Keep the final complete frame of the retired connection available alongside
// the current frame. The publisher can reconnect before a subscriber wakes.
type publisherFrames[T any] struct {
	current *T
	retired *T
}

func (f *publisherFrames[T]) retire() {
	if f.current != nil {
		f.retired, f.current = f.current, nil
	}
}

type sharedFeed struct {
	mu          sync.Mutex
	subscribers map[*Subscription]struct{}
	close       func()

	enrollment  *readerEnrollment
	apps        publisherFrames[appClassification]
	cgroups     publisherFrames[classification]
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
	cgroups         *classification
	cgroupsRetired  *classification
	appScan         uint64
	skipUntil       uint64
	retryEnrollment bool
}

// Subscribe registers a live reader. The job starts Run after publishing its
// own readiness and closes the reader after Run returns.
func (s *Service) Subscribe(ctx context.Context, reader Reader, warn func(string, ...any), job string) (*Subscription, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.feed == nil {
		f := &sharedFeed{subscribers: make(map[*Subscription]struct{})}
		closeFeed, err := s.open(context.Background(), f.publish, warn)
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
			counts: newScopedCounts(),
			warn:   warn,
			job:    job,
		},
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subscribers[sub] = struct{}{}
	sub.appScan = f.appScan
	sub.cgroupsRetired = f.cgroups.retired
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
	case m.role == "cgroups" && m.closed:
		f.cgroups.retire()
	case m.role == "cgroups":
		f.cgroups.current = &m
	case m.closed:
		f.apps.retire()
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
	default:
		f.appScan++
		scan := &appClassification{
			message:    m,
			enrollment: f.enrollment,
			number:     f.appScan,
		}
		if previous := f.apps.current; previous != nil {
			scan.previousEnd = previous.message.end
		}
		f.apps.current = scan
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
	e, apps := f.enrollment, f.apps
	appScan, appBoundary, cgroups := f.appScan, f.appBoundary, f.cgroups
	f.mu.Unlock()

	changed := e != s.enrollment
	if final := apps.retired; changed && final != nil && final.enrollment == s.enrollment && final.number > s.appScan {
		// The last complete frame remains valid even when its publisher
		// disconnects before the consumer starts processing it.
		s.applyScan(final)
	}
	if appBoundary > s.appScan {
		// A newer connection replaced scans from the old one before this
		// job could apply them. Its previous app assignments may be stale.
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
	if current := apps.current; current != nil && current.enrollment == e && current.number > s.appScan {
		s.applyScan(current)
	}
	if final := cgroups.retired; final != nil && final != s.cgroupsRetired {
		if final != s.cgroups {
			s.runtime.setCgroups(s.ctx, final.cgroups)
		}
		s.runtime.setCgroups(s.ctx, nil)
		s.cgroups, s.cgroupsRetired = nil, final
	}
	if current := cgroups.current; current != nil && current != s.cgroups {
		s.runtime.setCgroups(s.ctx, current.cgroups)
		s.cgroups = current
	}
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
