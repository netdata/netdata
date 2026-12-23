// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"

	"github.com/netdata/netdata/go/plugins/logger"
)

// JobStoreConfig defines an independent journal per job under a dedicated root.
// Every job uses owner retention and unique journal timestamps. Encoders must
// include the observation time as _SOURCE_REALTIME_TIMESTAMP (see WriterConfig).
type JobStoreConfig[T any] struct {
	Root   string
	Source string
	Host   *HostIdentity
	// RestrictRoot optionally prepares the root before opening any stream.
	RestrictRoot func(string) error
	// DefaultPolicy bounds retention if a job's saved policy is missing or malformed.
	// Both the age and the size must be positive, as for Record.
	DefaultPolicy Policy
	QueueCapacity int
	NewEncoder    func() Encoder[T]
}

// JobStore is a process service. The job owns the writer while recording.
// The store handles retention after the job stops, including across restarts.
// A namespace must have a single managing service.
type JobStore[T any] struct {
	*logger.Logger
	cfg     JobStoreConfig[T]
	running chan struct{}
	sweep   chan struct{}

	mu      sync.Mutex
	closed  bool
	streams map[string]*jobSlot[T]
}

// NewJobStore creates a store without touching disk. Without Run the store
// only supports discovery and read-only scans, as in a terminal.
func NewJobStore[T any](cfg JobStoreConfig[T]) *JobStore[T] {
	if cfg.Root == "" || cfg.Source == "" || cfg.Host == nil || cfg.NewEncoder == nil ||
		cfg.DefaultPolicy.MaxSize == 0 || cfg.DefaultPolicy.MaxDuration <= 0 {
		panic("eventjournal: incomplete job store configuration")
	}
	return &JobStore[T]{
		Logger:  logger.New().With("journal", cfg.Source),
		cfg:     cfg,
		running: make(chan struct{}),
		sweep:   make(chan struct{}, 1),
		streams: make(map[string]*jobSlot[T]),
	}
}

// Run maintains existing streams at startup and once an hour. Each live
// writer also enforces retention independently of this loop.
func (s *JobStore[T]) Run(ctx context.Context) {
	close(s.running)
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		// A stalled disk must not hold up process shutdown.
		err := await(ctx, func() error { return s.Maintain(ctx) })
		if err != nil && ctx.Err() == nil && !errors.Is(err, ErrClosed) {
			s.Warningf("journal maintenance: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Finalize prevents new opens and closes remaining writers, even if a job
// has not stopped yet. A canceled operation keeps its slot until it returns.
func (s *JobStore[T]) Finalize(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	streams := slices.Collect(maps.Values(s.streams))
	s.mu.Unlock()
	var wg sync.WaitGroup
	errs := make([]error, len(streams))
	for i, stream := range streams {
		wg.Go(func() {
			stream.busy <- struct{}{}
			defer stream.unlock()
			errs[i] = stream.close()
		})
	}
	return await(ctx, func() error {
		wg.Wait()
		return errors.Join(errs...)
	})
}

// Maintain waits for Run and checks idle streams once. Live writers manage
// their own retention. A busy stream can be checked on the next pass.
// A failure in one stream does not prevent maintenance of the others.
func (s *JobStore[T]) Maintain(ctx context.Context) error {
	select {
	case <-s.running:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case s.sweep <- struct{}{}:
		defer func() { <-s.sweep }()
	case <-ctx.Done():
		return ctx.Err()
	}
	names, err := s.names()
	if err != nil {
		return err
	}
	// Also revisit slots whose first open failed before creating a directory.
	s.mu.Lock()
	for name := range s.streams {
		names[name] = struct{}{}
	}
	s.mu.Unlock()
	var errs []error
	for name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.maintainStream(ctx, name); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		}
	}
	return errors.Join(errs...)
}

func (s *JobStore[T]) maintainStream(ctx context.Context, name string) error {
	// Never queue behind a producer, a slow close, or an active reader.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	slot := s.ensureSlot(name)
	select {
	case slot.busy <- struct{}{}:
		s.mu.Unlock()
		defer slot.unlock()
	default:
		s.mu.Unlock()
		return nil
	}
	if slot.writer != nil {
		return slot.closeFailed()
	}
	// A failed first open can leave a reservation without a directory.
	if _, err := os.Lstat(slot.dir); errors.Is(err, fs.ErrNotExist) {
		if slot.owner.Load() == nil {
			s.forget(name)
		}
		return nil
	} else if err != nil {
		return err
	}
	if err := s.restrictRoot(); err != nil {
		return err
	}
	host, err := s.cfg.Host.Fresh()
	if err != nil {
		return err
	}
	slot.confirmed = false
	if err := slot.maintainClosed(ctx, s.cfg.Source, s.cfg.DefaultPolicy, host); err != nil {
		return err
	}
	// A producer recovering from failure still owns its directory, even if
	// no writer is running and the last archive has expired.
	if slot.owner.Load() != nil {
		slot.confirmed = true
		return nil
	}
	retired, err := RetireEmptyStream(slot.dir, policyName)
	if err != nil {
		return err
	}
	if retired {
		s.forget(name)
	} else {
		slot.confirmed = true
	}
	return nil
}

// The lazy SDK log performs normal recovery, checkpointing and retention
// under the writer lease without creating a worker, queue or empty successor.
func (o *jobSlot[T]) maintainClosed(ctx context.Context, source string, policy Policy, host Host) error {
	sink, err := openSink(
		ctx,
		o.dir,
		source,
		policy,
		OwnerRetention,
		host,
		true,
		sinkOpen{
			mode:          sdkjournal.LogOpenLazy,
			resolvePolicy: retainedJobPolicy,
			archiveCache:  &o.archiveCache,
		},
	)
	if err != nil {
		return err
	}
	return sink.close()
}

func (s *JobStore[T]) forget(name string) {
	s.mu.Lock()
	delete(s.streams, name)
	s.mu.Unlock()
}

func (s *JobStore[T]) restrictRoot() error {
	if s.cfg.RestrictRoot != nil {
		if err := s.cfg.RestrictRoot(s.cfg.Root); err != nil {
			return fmt.Errorf("restrict the access to %s: %w", s.cfg.Root, err)
		}
	}
	return nil
}

// A slot serializes maintenance, handoff and writer operations for one
// directory. A released slot retains no writer resources after close.
type jobSlot[T any] struct {
	dir          string
	busy         chan struct{}
	owner        atomic.Pointer[JobRecorder[T]]
	writer       *Writer[T]
	binding      *jobBinding
	archiveCache archiveCache
	confirmed    bool // successful close or recovery of an unowned stream
}

func (o *jobSlot[T]) unlock() { <-o.busy }

// The caller holds mu.
func (s *JobStore[T]) ensureSlot(name string) *jobSlot[T] {
	slot := s.streams[name]
	if slot == nil {
		slot = &jobSlot[T]{
			dir:  filepath.Join(s.cfg.Root, name),
			busy: make(chan struct{}, 1),
		}
		s.streams[name] = slot
	}
	return slot
}

// acquire never holds the registry lock across disk I/O or a wait for another job.
func (s *JobStore[T]) acquire(ctx context.Context, name string, create bool) (*jobSlot[T], error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, ErrClosed
		}
		slot := s.streams[name]
		if slot == nil && create {
			slot = s.ensureSlot(name)
		}
		s.mu.Unlock()
		if slot == nil {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case slot.busy <- struct{}{}:
		}
		if err := ctx.Err(); err != nil {
			slot.unlock()
			return nil, err
		}
		// The slot may have been retired while we waited.
		s.mu.Lock()
		current := !s.closed && s.streams[name] == slot
		s.mu.Unlock()
		if current {
			return slot, nil
		}
		slot.unlock()
	}
}

func (s *JobStore[T]) names() (map[string]struct{}, error) {
	entries, err := os.ReadDir(s.cfg.Root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && jobStreamDirectory.MatchString(entry.Name()) {
			names[entry.Name()] = struct{}{}
		}
	}
	return names, nil
}

// Available reports whether the namespace contains any stream directories.
func (s *JobStore[T]) Available() bool {
	names, err := s.names()
	return err == nil && len(names) > 0
}

// Streams lists active and retained job histories in job name order.
func (s *JobStore[T]) Streams() ([]JobStream[T], error) {
	names, err := s.names()
	if err != nil {
		return nil, fmt.Errorf("list the journal streams: %w", err)
	}
	streams := make([]JobStream[T], 0, len(names))
	for name := range names {
		dir := filepath.Join(s.cfg.Root, name)
		job := name
		if policy, err := readPolicy(dir); err == nil {
			job = policy.Job
		}
		streams = append(streams, JobStream[T]{
			Job:   job,
			dir:   dir,
			store: s,
		})
	}
	slices.SortFunc(streams, func(a, b JobStream[T]) int { return strings.Compare(a.Job, b.Job) })
	return streams, nil
}

// JobStream identifies one retained or active stream. Readers never start a writer.
type JobStream[T any] struct {
	Job   string
	dir   string
	store *JobStore[T]
}

// Dir returns the directory to pass to Scan.
func (s *JobStream[T]) Dir() string { return s.dir }

// ReadOnly reports whether the process lacks a running writer service.
func (s *JobStream[T]) ReadOnly() bool {
	select {
	case <-s.store.running:
		return false
	default:
		return true
	}
}

// Flush confirms pending writes before a read. A closed stream was already
// flushed and archived at release or verified by startup maintenance.
func (s *JobStream[T]) Flush(ctx context.Context) error {
	if s.ReadOnly() {
		return ctx.Err()
	}
	return s.inspect(ctx, nil)
}

// Inventory confirms the journal cursor and file set for paging. Closed
// streams return archive headers only, without observed time ranges.
func (s *JobStream[T]) Inventory(ctx context.Context) (RetentionInventory, error) {
	if s.ReadOnly() {
		return RetentionInventory{}, ErrNotStarted
	}
	var inventory RetentionInventory
	if err := s.inspect(ctx, &inventory); err != nil {
		return RetentionInventory{}, err
	}
	return inventory, nil
}

func (s *JobStream[T]) inspect(ctx context.Context, inventory *RetentionInventory) error {
	slot, err := s.store.acquire(ctx, filepath.Base(s.dir), false)
	if err != nil {
		return err
	}
	if slot == nil {
		return ErrJournalReplaced
	}
	return await(ctx, func() error {
		defer slot.unlock()
		if slot.writer != nil {
			if inventory == nil {
				return slot.flush()
			}
			var err error
			*inventory, err = slot.writer.RetentionInventory()
			if err != nil {
				_ = slot.close()
			}
			return err
		}
		if !slot.confirmed {
			return ErrJournalReplaced
		}
		if inventory == nil {
			return nil
		}
		root, err := sdkjournal.InspectRootRetention(s.dir, s.store.cfg.Source)
		if err != nil {
			return err
		}
		for _, file := range root.Files {
			if file.Active {
				return ErrJournalReplaced
			}
		}
		inventory.RootRetentionInventory = root
		return nil
	})
}
