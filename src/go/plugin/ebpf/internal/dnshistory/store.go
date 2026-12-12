// SPDX-License-Identifier: GPL-3.0-or-later

// Package dnshistory owns the development eBPF plugin's local DNS history.
package dnshistory

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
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
	RetentionInventory() (eventjournal.RetentionInventory, error)
	Close() error
}

type Store struct {
	dir string
	now func() time.Time

	open func(context.Context, eventjournal.Policy) (streamWriter, error)

	isolated      bool
	boot          bootstrap
	queriesRemote *querySession
	session       uint64
	ready         bool
	stage         string
	admitted      uint64
	counts        historyCounts
	abort         chan error
	shutdownErr   error
	incoming      chan *ownerRequest

	fenced bool
	launch func(context.Context) (*companion, error)
	// The gate linearizes lifecycle transitions with the small, nonblocking
	// channel send. No I/O or recorder work runs under the gate.
	gate             sync.Mutex
	current          atomic.Pointer[Run]
	generation       uint64
	policy           eventjournal.Policy
	offSince         int64
	wallHigh         int64
	captureRecoverAt int64
	proof            Proof
	closed           bool
	queue            chan message
	changed          chan struct{}
	stop             chan struct{}
	done             chan struct{}
	queries          chan coverageQuery
	durableCursor    atomic.Uint64
	queryFiles       atomic.Pointer[eventjournal.QueryView]
}

type coverageQuery struct {
	after, before int64
	proof         Proof
	checkProof    bool
	reply         chan Coverage
}

// New constructs a process service without touching the filesystem.
func New() *Store {
	return newStore(eventjournal.StreamDir(Namespace, Owner), time.Now, queueCapacity)
}

// NewIsolated constructs the live plugin's producer. Only the companion opens a journal.
func NewIsolated() *Store {
	s := New()
	s.isolated = true
	s.launch = launchHistory
	s.boot = defaultBootstrap(s.dir)
	s.open = nil
	s.abort = make(chan error, 1)
	return s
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
	s.bindHost(eventjournal.DefaultHostConfig)
	return s
}

func (s *Store) bindHost(config func() eventjournal.HostConfig) {
	host := eventjournal.NewHostIdentity(config)
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		identity, err := host.Fresh()
		if err != nil {
			return nil, err
		}
		return openHistoryWriter(ctx, s.dir, policy, identity, 1024)
	}
}

func (s *Store) Dir() string { return s.dir }

// Run is owned by the process composition and called once. Cancellation closes
// admission before the worker drains. Finalize waits for the drain separately.
func (s *Store) Run(ctx context.Context) {
	s.gate.Lock()
	if s.current.Load() == nil && s.offSince == 0 {
		s.offSince = s.now().UnixMicro()
		s.wallHigh = s.offSince
	}
	s.gate.Unlock()
	if s.isolated {
		go s.supervise(logger.New())
	} else {
		go s.work()
	}
	<-ctx.Done()
	s.stopAdmission()
}

func (s *Store) stopAdmission() {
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
	if deadline, ok := ctx.Deadline(); ok && s.isolated {
		timer := time.AfterFunc(time.Until(deadline)-50*time.Millisecond, func() {
			select {
			case s.abort <- context.DeadlineExceeded:
			default:
			}
		})
		defer timer.Stop()
	}
	select {
	case <-s.done:
		return s.shutdownErr
	case <-ctx.Done():
		select {
		case s.abort <- ctx.Err():
		default:
		}
		return ctx.Err()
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
	return s.requestCoverage(ctx, coverageQuery{after: afterUsec, before: beforeUsec})
}

// Proof captures the published coverage claim before opening journal files.
func (s *Store) Proof() Proof {
	s.gate.Lock()
	defer s.gate.Unlock()
	return s.proofLocked()
}

// QueryView identifies the stream files available to a Logs scan.
func (s *Store) QueryView() *eventjournal.QueryView { return s.queryFiles.Load() }

// DurableCursor is the highest journal realtime confirmed by the writer.
// It remains safe as a paging anchor after eviction and clock rollback.
func (s *Store) DurableCursor() uint64 { return s.durableCursor.Load() }

func (s *Store) confirmJournalCursor(tail uint64) {
	// Only the recorder worker publishes flushed inventories.
	if tail > s.durableCursor.Load() {
		s.durableCursor.Store(tail)
	}
}

// CoverageAt only certifies checkpoints already durable at the beginning of
// the query. A checkpoint that catches up while the query is running can
// certify future queries, and may contain rows the current query never saw.
func (s *Store) CoverageAt(ctx context.Context, afterUsec, beforeUsec int64, proof Proof) Coverage {
	return s.requestCoverage(ctx, coverageQuery{after: afterUsec, before: beforeUsec, proof: proof, checkProof: true})
}

func (s *Store) requestCoverage(ctx context.Context, query coverageQuery) Coverage {
	if ctx.Err() != nil {
		return s.unconfirmedCoverage()
	}
	query.reply = make(chan Coverage, 1)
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
	return s.unconfirmedCoverage()
}

func (s *Store) unconfirmedCoverage() Coverage {
	return Coverage{
		State:     StateUnknown,
		Reason:    ReasonRecorderBusy,
		Recording: s.current.Load().recording(),
	}
}
