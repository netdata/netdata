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
func (s *Store) Finalize(context.Context) error {
	s.mu.Lock()
	s.closed = true
	streams := slices.Collect(maps.Values(s.streams))
	s.mu.Unlock()

	errs := make([]error, len(streams))
	var wg sync.WaitGroup
	for i, stream := range streams {
		wg.Go(func() { errs[i] = stream.close() })
	}
	wg.Wait()
	return errors.Join(errs...)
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
	stream, err := s.stream(name)
	if err != nil {
		return err
	}
	writer, err := stream.open(ctx)
	if err != nil {
		return err
	}
	inventory, err := writer.RetentionInventory()
	if err != nil {
		stream.discard(writer)
		return err
	}
	if inventory.Summary().Rows > 0 {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || stream.recorded {
		return nil
	}
	if setAside, err := hasSetAsideFiles(stream.dir); err != nil || setAside {
		return err
	}
	delete(s.streams, name)
	return errors.Join(stream.close(), removeStream(stream.dir))
}

// stream returns the state of a stream and opens nothing.
func (s *Store) stream(name string) (*openStream, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.streamLocked(name)
}

func (s *Store) streamLocked(name string) (*openStream, error) {
	if s.closed {
		return nil, eventjournal.ErrClosed
	}
	stream, ok := s.streams[name]
	if !ok {
		stream = &openStream{
			dir:      filepath.Join(s.root, name),
			host:     s.host,
			restrict: s.restrict,
		}
		s.streams[name] = stream
	}
	return stream, nil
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
	name := streamName(job)
	s.mu.Lock()
	stream, err := s.streamLocked(name)
	if err == nil {
		stream.recorded = true
	}
	s.mu.Unlock()
	if err != nil {
		return nil, err
	}
	r := &Recorder{
		Stream: Stream{
			Job:   job,
			dir:   stream.dir,
			store: s,
		},
		stream: stream,
	}
	var writer *journalWriter
	err = await(ctx, func() (err error) {
		writer, err = stream.configure(ctx, job, policy)
		return err
	})
	if err != nil {
		r.Release()
		return nil, err
	}
	r.writer = writer
	return r, nil
}

// openStream is the state of a stream whose journal this process writes.
type openStream struct {
	dir      string
	host     *eventjournal.HostIdentity
	restrict func(root string) error
	recorded bool // a job writes it; under Store.mu

	mu     sync.Mutex // serializes opening and closing
	closed bool
	policy storedPolicy
	writer atomic.Pointer[journalWriter]
}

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
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed {
		return nil, eventjournal.ErrClosed
	}
	if o.policy == (storedPolicy{}) {
		// The stream is not open yet. Without a readable file there is nothing to keep.
		o.policy, _ = readPolicy(o.dir)
	}
	if o.policy != wanted {
		if writer := o.writer.Swap(nil); writer != nil {
			_ = writer.Close()
		}
		if err := o.restrictRoot(); err != nil {
			return nil, err
		}
		if err := savePolicy(o.dir, wanted); err != nil {
			return nil, fmt.Errorf("save the limits of the session history: %w", err)
		}
		o.policy = wanted
	}
	return o.openLocked(ctx)
}

// open returns the writer and opens the stream first if needed.
func (o *openStream) open(ctx context.Context) (*journalWriter, error) {
	if writer := o.writer.Load(); writer != nil {
		return writer, nil
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.openLocked(ctx)
}

func (o *openStream) openLocked(ctx context.Context) (*journalWriter, error) {
	if o.closed {
		return nil, eventjournal.ErrClosed
	}
	if writer := o.writer.Load(); writer != nil {
		return writer, nil
	}
	// Each time, because the directory can be deleted while the process runs.
	if err := o.restrictRoot(); err != nil {
		return nil, err
	}
	if o.policy == (storedPolicy{}) {
		policy, err := readPolicy(o.dir)
		if err != nil {
			// Whatever the file said, history with query text must not stay forever.
			policy.Policy = DefaultPolicy()
		}
		o.policy = policy
	}
	host, err := o.host.Fresh()
	if err != nil {
		return nil, err
	}
	writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[*row]{
		Dir:                 o.dir,
		Source:              journalName,
		Policy:              o.policy.Policy,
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
	o.writer.Store(writer)
	return writer, nil
}

// restrictRoot keeps other local users away from the query text of all streams. Nothing is written when that fails.
func (o *openStream) restrictRoot() error {
	root := filepath.Dir(o.dir)
	if err := o.restrict(root); err != nil {
		return fmt.Errorf("restrict the access to %s: %w", root, err)
	}
	return nil
}

// discard closes a writer that failed. The next open replaces it.
func (o *openStream) discard(writer *journalWriter) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.writer.CompareAndSwap(writer, nil) {
		_ = writer.Close() // the failure is known
	}
}

func (o *openStream) isClosed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.closed
}

func (o *openStream) close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.closed = true
	if writer := o.writer.Swap(nil); writer != nil {
		return writer.Close()
	}
	return nil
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
	s.store.mu.Lock()
	stream := s.store.streams[filepath.Base(s.dir)]
	s.store.mu.Unlock()
	if stream == nil {
		return nil
	}
	writer := stream.writer.Load()
	if writer == nil {
		return nil
	}
	err := await(ctx, writer.Flush)
	if errors.Is(err, eventjournal.ErrClosed) {
		return nil // closing it brought them to disk
	}
	return err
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
	r.store.mu.Lock()
	defer r.store.mu.Unlock()
	r.stream.recorded = false
}

// Open opens the journal unless it is open, and reports whether it was opened since the last call, by anyone. That sets
// damaged files aside, so rows that were stored before can be gone.
func (r *Recorder) Open(ctx context.Context) (reopened bool, err error) {
	var writer *journalWriter
	err = await(ctx, func() (err error) {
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
	var monotonic int64
	if host, err := r.stream.host.CachedFallback(); err == nil {
		monotonic = int64(host.MonotonicUsec())
	}
	for _, entry := range rows {
		entry.job, entry.monotonic = r.Job, monotonic
	}
	return r.use(ctx, func(writer *journalWriter) error {
		for _, entry := range rows {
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
	return await(ctx, func() error {
		err := f(writer)
		if err == nil {
			return nil
		}
		r.stream.discard(writer)
		if errors.Is(err, eventjournal.ErrClosed) && !r.stream.isClosed() {
			return errJournalReplaced
		}
		return err
	})
}

// await runs f and stops waiting for it when ctx ends, because a stalled disk can hold f for any time. A panic of f is
// an error, because nobody else can recover from it in this goroutine.
func await(ctx context.Context, f func() error) error {
	done := make(chan error, 1)
	go func() {
		err := errors.New("internal error")
		defer func() {
			if v := recover(); v != nil {
				err = fmt.Errorf("internal error: %v", v)
			}
			done <- err
		}()
		err = f()
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
