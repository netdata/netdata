// SPDX-License-Identifier: GPL-3.0-or-later

// Package sessionhistory keeps what the sessions of a SQL Server did: samples of the running and blocked sessions,
// and the times without samples. Each job has a journal stream of its own, so a busy server cannot push out the
// history of another one.
package sessionhistory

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

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

const (
	// Namespace is the directory of the streams in the Agent log directory.
	Namespace   = "mssql/session-history"
	journalName = "session-history"

	// A sample has about 200 rows, and a job flushes after each. More rows come at once only when a gap is filled.
	queueCapacity = 1000

	maintenanceInterval = time.Hour
)

type journalWriter = eventjournal.Writer[*row]

// Store owns the streams of all jobs of the process. As a process service it opens the streams that exist at start
// and keeps them open until shutdown, whether a job writes them or not. So retention also ends the history of jobs
// that are gone.
type Store struct {
	*logger.Logger
	root     string
	host     *eventjournal.HostIdentity
	restrict func(root string) error
	running  chan struct{} // closed when Run starts

	mu      sync.Mutex
	closed  bool
	streams map[string]*openStream // by directory name
}

// NewStore returns the store of the streams under root. It opens nothing until Run, so a process that does not run it,
// such as a plugin started in a terminal, can only read.
func NewStore(root string, host *eventjournal.HostIdentity) *Store {
	return &Store{
		Logger:   logger.New().With("collector", "mssql"),
		root:     root,
		host:     host,
		restrict: restrictDir,
		running:  make(chan struct{}),
		streams:  make(map[string]*openStream),
	}
}

// Run opens the streams that exist and keeps them within their limits until ctx ends.
func (s *Store) Run(ctx context.Context) {
	close(s.running)
	ticker := time.NewTicker(maintenanceInterval)
	defer ticker.Stop()
	for {
		// A stalled disk must not hold the shutdown.
		_ = await(ctx, func() error {
			s.maintain(ctx)
			return nil
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// Finalize closes every stream after writing the queued rows. Jobs can still run then: they get
// eventjournal.ErrClosed.
func (s *Store) Finalize(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	streams := slices.Collect(maps.Values(s.streams))
	s.mu.Unlock()

	errs := make([]error, len(streams))
	var wg sync.WaitGroup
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

// maintain opens the streams that are not open and removes those that no job writes and that have no rows left.
func (s *Store) maintain(ctx context.Context) {
	names, err := s.names()
	if err != nil {
		s.Warningf("listing the session history: %v", err)
		return
	}
	for _, name := range names {
		if ctx.Err() != nil {
			return
		}
		if err := s.maintainStream(ctx, name); err != nil && ctx.Err() == nil &&
			!errors.Is(err, eventjournal.ErrClosed) {
			s.Warningf("session history %s: %v", name, err)
		}
	}
}

func (s *Store) maintainStream(ctx context.Context, name string) error {
	stream, err := s.acquire(ctx, name, true)
	if err != nil {
		return err
	}
	defer stream.unlock()
	if _, err := stream.open(ctx); err != nil {
		return err
	}
	// Keep the reservation through removal. A recorder may release during the
	// inventory, but there can be no later append until we give up the stream.
	inventory, err := stream.inventory()
	if err != nil || inventory.Summary().Rows > 0 || stream.owner.Load() != nil {
		return err
	}
	if err := stream.close(); err != nil {
		return err
	}
	retired, err := eventjournal.RetireEmptyStream(stream.dir, policyName)
	if err != nil {
		return err
	}
	if !retired {
		// Held files and damaged history still need the writer's maintenance.
		_, err := stream.open(ctx)
		return err
	}
	s.mu.Lock()
	delete(s.streams, name)
	s.mu.Unlock()
	return nil
}

// acquire reserves one stream. Store.mu protects only the registry, never a
// wait for the journal or the filesystem. Readers only consult existing writers.
func (s *Store) acquire(ctx context.Context, name string, create bool) (*openStream, error) {
	for {
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return nil, eventjournal.ErrClosed
		}
		stream := s.streams[name]
		if stream == nil && create {
			stream = &openStream{
				dir:      filepath.Join(s.root, name),
				host:     s.host,
				restrict: s.restrict,
				busy:     make(chan struct{}, 1),
			}
			s.streams[name] = stream
		}
		s.mu.Unlock()
		if stream == nil {
			return nil, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case stream.busy <- struct{}{}:
		}
		if err := ctx.Err(); err != nil {
			stream.unlock()
			return nil, err
		}
		// Maintenance may have removed the stream while we waited.
		s.mu.Lock()
		current := !s.closed && s.streams[name] == stream
		s.mu.Unlock()
		if current {
			return stream, nil
		}
		stream.unlock()
	}
}

// names lists the directories of the streams.
func (s *Store) names() ([]string, error) {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}

// Available reports whether there is any history.
func (s *Store) Available() bool {
	names, err := s.names()
	return err == nil && len(names) > 0
}

// Streams returns the history of every job that has one, by job name.
func (s *Store) Streams() ([]*Stream, error) {
	names, err := s.names()
	if err != nil {
		return nil, fmt.Errorf("list the session history: %w", err)
	}
	streams := make([]*Stream, len(names))
	for i, name := range names {
		dir := filepath.Join(s.root, name)
		job := name
		if policy, err := readPolicy(dir); err == nil {
			job = policy.Job
		}
		streams[i] = &Stream{
			Job:   job,
			dir:   dir,
			store: s,
		}
	}
	slices.SortFunc(streams, func(a, b *Stream) int { return strings.Compare(a.Job, b.Job) })
	return streams, nil
}

// Record gives a job the write access to its stream and creates the stream if there is none. It waits for Run. The
// job MUST call Release when it stops, and only one job of a name may record at a time.
func (s *Store) Record(ctx context.Context, job string, policy eventjournal.Policy) (*Recorder, error) {
	select {
	case <-s.running:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	stream, err := s.acquire(ctx, streamName(job), true)
	if err != nil {
		return nil, err
	}
	if stream.owner.Load() != nil {
		stream.unlock()
		return nil, eventjournal.ErrStreamBusy
	}
	r := &Recorder{
		Stream: Stream{
			Job:   job,
			dir:   stream.dir,
			store: s,
		},
		stream: stream,
	}
	stream.owner.Store(r)
	err = awaitStream(ctx, stream, func() (err error) {
		r.writer, err = stream.configure(ctx, job, policy)
		return err
	})
	if err != nil {
		r.Release()
		return nil, err
	}
	return r, nil
}

// openStream is the state of a stream whose journal this process writes.
type openStream struct {
	dir      string
	host     *eventjournal.HostIdentity
	restrict func(root string) error

	// Release can relinquish ownership immediately. The next owner still
	// waits for the previous operation to finish, even after cancellation.
	owner      atomic.Pointer[Recorder]
	busy       chan struct{} // protects the policy, writer and its host
	policy     storedPolicy
	writer     *journalWriter
	writerHost eventjournal.Host
}

func (o *openStream) unlock() { <-o.busy }

// configure sets the job and the limits of the stream and opens it.
func (o *openStream) configure(
	ctx context.Context,
	job string,
	policy eventjournal.Policy,
) (*journalWriter, error) {
	wanted := storedPolicy{
		Version: policyVersion,
		Job:     job,
		Policy:  policy,
	}
	if err := o.loadPolicy(); err != nil {
		return nil, err
	}
	if o.policy != wanted {
		if err := o.close(); err != nil {
			return nil, err
		}
		if err := o.restrictRoot(); err != nil {
			return nil, err
		}
		if err := savePolicy(o.dir, wanted); err != nil {
			// Replacement can succeed before the directory sync fails. The
			// next owner or maintenance pass must check what is on disk.
			o.policy = storedPolicy{}
			return nil, fmt.Errorf("save the limits of the session history: %w", err)
		}
		o.policy = wanted
	}
	// A predecessor may have released without flushing. Its complete durable
	// history must be visible to the successor's first recovery scan.
	if o.writer != nil {
		if err := o.flush(); err != nil {
			return nil, err
		}
	}
	return o.open(ctx)
}

// open returns the writer and opens the stream first if needed.
func (o *openStream) open(ctx context.Context) (*journalWriter, error) {
	if o.writer != nil {
		return o.writer, nil
	}
	// Each time, because the directory can be deleted while the process runs.
	if err := o.restrictRoot(); err != nil {
		return nil, err
	}
	if err := o.loadPolicy(); err != nil {
		return nil, err
	}
	policy := o.policy.Policy
	if o.policy == (storedPolicy{}) {
		// A missing or malformed policy cannot keep query text around forever.
		policy = DefaultPolicy()
	}
	host, err := o.host.Fresh()
	if err != nil {
		return nil, err
	}
	writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[*row]{
		Dir:                 o.dir,
		Source:              journalName,
		Policy:              policy,
		UniqueOwnerRealtime: true,
		Host:                host,
		Encoder:             rowEncoder{},
		QueueCapacity:       queueCapacity,
		Name:                "mssql session history",
	})
	if err != nil {
		return nil, err
	}
	if err := writer.Start(); err != nil {
		return nil, err
	}
	o.writer, o.writerHost = writer, host
	return writer, nil
}

func (o *openStream) loadPolicy() error {
	if o.policy != (storedPolicy{}) {
		return nil
	}
	policy, err := readPolicy(o.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, errInvalidPolicy) {
		return fmt.Errorf("read the limits of the session history: %w", err)
	}
	o.policy = policy
	return nil
}

// restrictRoot keeps other local users away from the query text of all streams. Nothing is written when that fails.
func (o *openStream) restrictRoot() error {
	root := filepath.Dir(o.dir)
	if err := o.restrict(root); err != nil {
		return fmt.Errorf("restrict the access to %s: %w", root, err)
	}
	return nil
}

func (o *openStream) close() error {
	if o.writer == nil {
		return nil
	}
	writer := o.writer
	o.writer, o.writerHost = nil, nil
	return writer.Close()
}

func (o *openStream) flush() error {
	if err := o.writer.Flush(); err != nil {
		_ = o.close()
		return err
	}
	return nil
}

func (o *openStream) inventory() (eventjournal.RetentionInventory, error) {
	inventory, err := o.writer.RetentionInventory()
	if err != nil {
		_ = o.close()
	}
	return inventory, err
}

// Stream reads the history of one job.
type Stream struct {
	Job   string
	dir   string
	store *Store
}

// Dir is the directory of the journal.
func (s *Stream) Dir() string { return s.dir }

// Flush brings the rows to disk that the process has queued, so that a reader finds them.
func (s *Stream) Flush(ctx context.Context) error {
	if s.ReadOnly() {
		return ctx.Err()
	}
	return s.withWriter(ctx, (*openStream).flush)
}

func (s *Stream) withWriter(ctx context.Context, f func(*openStream) error) error {
	stream, err := s.store.acquire(ctx, filepath.Base(s.dir), false)
	if err != nil {
		return err
	}
	if stream == nil {
		return errJournalReplaced
	}
	if stream.writer == nil {
		stream.unlock()
		return errJournalReplaced
	}
	return awaitStream(ctx, stream, func() error { return f(stream) })
}

// ReadOnly reports whether this process has no running writer service.
func (s *Stream) ReadOnly() bool {
	select {
	case <-s.store.running:
		return false
	default:
		return true
	}
}

// Inventory flushes and inspects an existing writer, including a retired job's.
// A terminal cannot confirm another process's cursor.
func (s *Stream) Inventory(ctx context.Context) (eventjournal.RetentionInventory, error) {
	if s.ReadOnly() {
		return eventjournal.RetentionInventory{}, eventjournal.ErrNotStarted
	}
	var inventory eventjournal.RetentionInventory
	err := s.withWriter(ctx, func(stream *openStream) (err error) {
		inventory, err = stream.inventory()
		return err
	})
	if err != nil {
		return eventjournal.RetentionInventory{}, err
	}
	return inventory, nil
}

// Recorder writes the history of one job. It is not safe for concurrent use.
//
// Rows go only to the journal that Record or the last Open has returned with. After an error the caller MUST call Open
// before it adds more.
type Recorder struct {
	Stream
	stream *openStream
	writer *journalWriter
}

var errJournalReplaced = errors.New("the journal was closed and has to be opened again")

// Release ends the write access. The stream stays open.
func (r *Recorder) Release() {
	r.stream.owner.CompareAndSwap(r, nil)
}

func (r *Recorder) run(ctx context.Context, f func() error) error {
	stream, err := r.store.acquire(ctx, filepath.Base(r.dir), false)
	if err != nil {
		return err
	}
	if stream == nil {
		return eventjournal.ErrClosed
	}
	if stream.owner.Load() != r {
		stream.unlock()
		return eventjournal.ErrClosed
	}
	return awaitStream(ctx, stream, f)
}

// Open opens the journal unless it is open, and reports whether it was opened since the last call, by anyone. That sets
// damaged files aside, so rows that were stored before can be gone.
func (r *Recorder) Open(ctx context.Context) (reopened bool, err error) {
	var writer *journalWriter
	err = r.run(ctx, func() (err error) {
		writer, err = r.stream.open(ctx)
		return err
	})
	if err != nil {
		return false, err
	}
	reopened = writer != r.writer
	r.writer = writer
	return reopened, nil
}

// AddSample queues the rows of a sample. The sample is in the history only after Flush. StoredSessions counts the
// sessions that an interrupted write has stored already.
func (r *Recorder) AddSample(ctx context.Context, sample Sample, sessions []Session) error {
	sample.StoredSessions += len(sessions)
	rows := make([]*row, 0, len(sessions)+1)
	for i := range sessions {
		rows = append(rows, &row{
			sample:  &sample,
			session: &sessions[i],
		})
	}
	// Last, because readers ignore the sessions of a sample without it.
	return r.add(ctx, append(rows, &row{
		sample: &sample,
	})...)
}

// AddFailure queues a failed sample.
func (r *Recorder) AddFailure(ctx context.Context, failure Failure) error {
	return r.add(ctx, &row{
		failure: &failure,
	})
}

// AddGap queues a gap.
func (r *Recorder) AddGap(ctx context.Context, gap Gap) error {
	return r.add(ctx, &row{
		gap: &gap,
	})
}

func (r *Recorder) add(ctx context.Context, rows ...*row) error {
	return r.use(ctx, func(writer *journalWriter) error {
		monotonic := int64(r.stream.writerHost.MonotonicUsec())
		for _, entry := range rows {
			entry.job, entry.monotonic = r.Job, monotonic
			err := writer.Write(entry)
			if errors.Is(err, eventjournal.ErrQueueFull) {
				// This is the only producer, so the queue is empty after a flush.
				if err = writer.Flush(); err == nil {
					err = writer.Write(entry)
				}
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// Flush returns when all queued rows are on disk. After an error none of them is certain to be there.
func (r *Recorder) Flush(ctx context.Context) error {
	return r.use(ctx, (*journalWriter).Flush)
}

func (r *Recorder) use(ctx context.Context, f func(*journalWriter) error) error {
	writer := r.writer
	return r.run(ctx, func() error {
		if writer != r.stream.writer {
			return errJournalReplaced
		}
		if err := f(writer); err != nil {
			_ = r.stream.close()
			return err
		}
		return nil
	})
}

// await runs f and stops waiting for it when ctx ends, because a stalled disk can hold f for any time. A panic of f is
// an error, because nobody else can recover from it in this goroutine.
func await(ctx context.Context, f func() error) error {
	return awaitStream(ctx, nil, f)
}

// When a stream is reserved, transfer its reservation to the operation. Only
// completion releases the stream, even if the caller stops waiting.
func awaitStream(ctx context.Context, stream *openStream, f func() error) error {
	done := make(chan error, 1)
	go func() {
		err := errors.New("internal error")
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("internal error: %v", v)
			}
			done <- err
		}()
		if stream != nil {
			defer stream.unlock()
		}
		err = f()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
