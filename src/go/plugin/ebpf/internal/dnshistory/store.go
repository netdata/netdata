// SPDX-License-Identifier: GPL-3.0-or-later

// Package dnshistory owns the development eBPF plugin's local DNS history.
package dnshistory

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	Namespace = "ebpf-dns"
	Owner     = "node"
	Source    = "dns"

	DefaultMaxSize          = 256 << 20
	DefaultMaxDuration      = 24 * time.Hour
	DefaultRotationDuration = 15 * time.Minute

	// Bound the capture handoff independently of the journal driver's queue.
	// At sustained overload, rejection preserves tracker and viewer progress.
	queueCapacity = 4096
	queryBudget   = 500 * time.Millisecond
)

type streamWriter interface {
	Write(dns.Event) error
	Flush() error
	RetentionInventory() (sdkjournal.RootRetentionInventory, error)
	Close() error
}

type Store struct {
	dir string
	now func() time.Time

	open func(context.Context, eventjournal.Policy) (streamWriter, error)

	// The gate linearizes lifecycle transitions with the small, nonblocking
	// channel send. No I/O or recorder work runs under the gate.
	gate            sync.Mutex
	current         atomic.Pointer[Run]
	generation      uint64
	skipped         skippedRuns
	closed          bool
	queue           chan message
	changed         chan struct{}
	stop            chan struct{}
	done            chan struct{}
	queries         chan coverageQuery
	verifiedThrough atomic.Int64
	queryFiles      atomic.Pointer[queryView]
}

type Run struct {
	store           *Store
	generation      uint64
	start           int64
	policy          eventjournal.Policy
	startup         bool
	dropped         atomic.Uint64
	droppedEarliest atomic.Int64
	end             atomic.Int64
	lastSample      atomic.Pointer[checkpoint]
	tracked         bool        // protected by Store.gate
	preceding       skippedRuns // immutable after the first queued message or worker claim
}

// Consecutive runs that ended without the worker seeing them share one
// bounded aggregate. It belongs to the next claimed run, or to the off
// transition if the worker catches up before any new run starts.
type skippedRuns struct {
	generation    uint64
	after, before int64
	earliestDrop  int64
	losses        Losses
	captureLoss   captureLossHorizon
	policy        eventjournal.Policy
}

type message struct {
	run        *Run
	event      dns.Event
	checkpoint *checkpoint
}

type checkpoint struct {
	at              int64
	verifiedThrough int64
	stats           dns.Stats
	dropped         uint64
	droppedEarliest int64
}

type coverageQuery struct {
	after, before int64
	proof         int64
	reply         chan Coverage
}

// New constructs a process service without touching the filesystem.
func New() *Store {
	return newStore(eventjournal.StreamDir(Namespace, Owner), time.Now, queueCapacity)
}

func newStore(dir string, now func() time.Time, capacity int) *Store {
	s := &Store{
		dir:     dir,
		now:     now,
		queue:   make(chan message, capacity),
		changed: make(chan struct{}, 1),
		stop:    make(chan struct{}),
		done:    make(chan struct{}),
		queries: make(chan coverageQuery),
	}
	host := eventjournal.NewHostIdentity(eventjournal.DefaultHostConfig)
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		identity, err := host.Fresh()
		if err != nil {
			return nil, err
		}
		writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[dns.Event]{
			Dir:                 dir,
			Source:              Source,
			Policy:              policy,
			Host:                identity,
			Encoder:             encoder{},
			QueueCapacity:       1024,
			Name:                "DNS history",
			UniqueOwnerRealtime: true,
		})
		if err != nil {
			return nil, err
		}
		_ = writer.Start()
		return writer, nil
	}
	return s
}

func (s *Store) Dir() string { return s.dir }

// Run is owned by the process composition and called once. Cancellation closes
// admission before the worker drains. Finalize waits for the drain separately.
func (s *Store) Run(ctx context.Context) {
	startedAt := s.now().UnixMicro()
	go s.work(startedAt)
	<-ctx.Done()
	s.gate.Lock()
	defer s.gate.Unlock()
	s.closed = true
	if active := s.current.Swap(nil); active != nil {
		s.retire(active, s.now().UnixMicro())
	}
	close(s.stop)
}

// Finalize waits for queued work and the final durable checkpoint. A stalled
// filesystem cannot extend the process's shutdown budget.
func (s *Store) Finalize(ctx context.Context) error {
	select {
	case <-s.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Begin starts one capture generation. Job ownership must stop the previous
// reader before attaching the new run. Storage ownership changes on the worker
// only after draining preceding messages.
func (s *Store) Begin(policy eventjournal.Policy) *Run {
	return s.begin(&Run{store: s, policy: policy})
}

// BeginStartup records a gap until capture starts, history is turned off,
// or the process exits. An operational failure leaves the gap open for retry.
func (s *Store) BeginStartup(policy eventjournal.Policy) *Run {
	return s.begin(&Run{store: s, policy: policy, startup: true})
}

// BeginCapture installs the callbacks before establishing the checkpoint baseline.
// The caller keeps packet reads and snapshots stopped until it returns.
func (s *Store) BeginCapture(ctx context.Context, policy eventjournal.Policy, attach func(func(dns.Event), func(dns.HistoryCheckpoint))) (*Run, error) {
	run := &Run{store: s, policy: policy}
	attach(run.Record, run.captureCheckpoint)
	if err := ctx.Err(); err != nil {
		attach(nil, nil)
		return nil, err
	}
	return s.begin(run), nil
}

func (s *Store) begin(run *Run) *Run {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.beginLocked(run)
}

func (s *Store) beginLocked(run *Run) *Run {
	if s.closed {
		return run
	}
	now := s.now().UnixMicro()
	s.generation++
	run.generation, run.start = s.generation, now
	if old := s.current.Swap(run); old != nil {
		s.retire(old, now)
	}
	s.notify()
	return run
}

// Record runs synchronously under the capture lock. The transaction contains
// only value fields and an immutable parsed DNS name.
func (r *Run) Record(e dns.Event) {
	r.offer(message{run: r, event: e})
}

// Checkpoint runs in capture order after expirations and socket loss sampling.
// If busy, the next checkpoint still carries all cumulative loss counters.
func (r *Run) Checkpoint(usec int64, stats dns.Stats) {
	r.captureCheckpoint(dns.HistoryCheckpoint{AtUsec: usec, VerifiedThroughUsec: usec, Stats: stats})
}

func (r *Run) captureCheckpoint(sample dns.HistoryCheckpoint) {
	r.offer(message{
		run: r,
		checkpoint: &checkpoint{
			at:              sample.AtUsec,
			verifiedThrough: sample.VerifiedThroughUsec,
			stats:           sample.Stats,
			dropped:         r.dropped.Load(),
			droppedEarliest: r.droppedEarliest.Load(),
		},
	})
}

func (r *Run) offer(m message) {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.Load() != r {
		return
	}
	if m.checkpoint != nil {
		r.lastSample.Store(m.checkpoint)
	}
	// All producers hold gate. The worker can only make more space, so
	// publishing a new run's control evidence before the send is safe.
	if len(s.queue) < cap(s.queue) {
		s.claim(r)
		s.queue <- m
		if m.checkpoint != nil {
			r.droppedEarliest.Store(0)
		}
	} else if m.checkpoint == nil {
		r.dropped.Add(1)
		old := r.droppedEarliest.Load()
		if m.event.TimestampUsec > 0 && (old == 0 || m.event.TimestampUsec < old) {
			r.droppedEarliest.Store(m.event.TimestampUsec)
		}
	}
}

func (s *Store) claim(r *Run) {
	if !r.tracked {
		r.tracked = true
		r.preceding = s.skipped
		s.skipped = skippedRuns{}
	}
}

func (s *Store) retire(r *Run, end int64) {
	r.end.Store(end)
	if r.tracked {
		return
	}
	missed := &s.skipped
	after, before := min(r.start, end), max(r.start, end)
	if before == after && before < math.MaxInt64 {
		before++
	}
	if missed.generation == 0 || after < missed.after {
		missed.after = after
	}
	missed.before = max(missed.before, before)
	missed.generation, missed.policy = r.generation, r.policy
	missed.losses.QueueRejected += r.dropped.Load()
	if oldest := r.droppedEarliest.Load(); oldest > 0 && (missed.earliestDrop == 0 || oldest < missed.earliestDrop) {
		missed.earliestDrop = oldest
	}
	if sample := r.lastSample.Load(); sample != nil {
		missed.captureLoss.merge(missed.losses.addCapture(*sample, dns.Stats{}))
	}
}

func (r *Run) recording() bool { return r != nil && !r.startup }

// EndStartup establishes the off state when the job runs with history disabled.
func (s *Store) EndStartup() {
	if run := s.current.Load(); run != nil && run.startup {
		run.End()
	}
}

// AwaitRetry keeps coverage unknown if capture attached but startup timed out.
// The failed attempt can only replace its own generation.
func (r *Run) AwaitRetry() {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.Load() == r {
		s.beginLocked(&Run{store: s, policy: r.policy, startup: true})
	}
}

// End closes this generation's admission without waiting for storage.
func (r *Run) End() {
	s := r.store
	s.gate.Lock()
	defer s.gate.Unlock()
	if s.current.CompareAndSwap(r, nil) {
		s.retire(r, s.now().UnixMicro())
		s.notify()
	}
}

func (s *Store) notify() {
	select {
	case s.changed <- struct{}{}:
	default:
	}
}

// Coverage returns evidence from the owner, with a bounded wait even if
// storage is stalled. The input window is half-open Unix microseconds.
func (s *Store) Coverage(ctx context.Context, afterUsec, beforeUsec int64) Coverage {
	return s.CoverageAt(ctx, afterUsec, beforeUsec, math.MaxInt64)
}

// VerifiedThrough returns the exclusive upper bound of a durable checkpoint.
// Read it before opening the journal files to keep proof of coverage aligned
// with the rows that the query could see.
func (s *Store) VerifiedThrough() int64 { return s.verifiedThrough.Load() }

// CoverageAt only certifies checkpoints already durable at the beginning of
// the query. A checkpoint that catches up while the query is running can
// certify future queries, and may contain rows the current query never saw.
func (s *Store) CoverageAt(ctx context.Context, afterUsec, beforeUsec, proofUsec int64) Coverage {
	query := coverageQuery{
		after:  afterUsec,
		before: beforeUsec,
		proof:  proofUsec,
		reply:  make(chan Coverage, 1),
	}
	ctx, cancel := context.WithTimeout(ctx, queryBudget)
	defer cancel()
	select {
	case s.queries <- query:
		select {
		case result := <-query.reply:
			return result
		case <-ctx.Done():
		}
	case <-s.done:
	case <-ctx.Done():
	}
	return Coverage{
		State:     StateUnknown,
		Reason:    ReasonRecorderBusy,
		Recording: s.current.Load().recording(),
	}
}
