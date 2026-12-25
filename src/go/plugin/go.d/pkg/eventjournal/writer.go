// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

const (
	defaultQueueCapacity      = 10000
	defaultFlushInterval      = 1 * time.Second
	maxRetentionSweepInterval = 1 * time.Hour
	minRetentionSweepInterval = 1 * time.Second
	defaultWriterName         = "event journal"
)

var (
	// ErrQueueFull is returned by Write when the queue has no free slot; the entry is not written.
	ErrQueueFull = errors.New("journal writer queue is full")
	// ErrClosed is returned after Close, and by a Flush that loses a race with Close.
	ErrClosed = errors.New("journal writer is closed")
	// ErrNotStarted is returned by Write and Flush before Start.
	ErrNotStarted = errors.New("journal writer is not started")
	// ErrStreamBusy is returned when another writer owns the stream directory.
	ErrStreamBusy = errors.New("journal stream already has a writer")
)

// Encoder writes one entry's fields and timestamp. The writer calls it from its single worker goroutine, so an
// encoder may keep reusable state without locking. An error stops the stream.
type Encoder[T any] interface {
	Encode(entry T, fields *Fields) error
}

// EntryCounts keeps auxiliary records, such as decode errors, separate from
// the events that the producer counts as accepted.
type EntryCounts struct {
	Primary   uint64
	Auxiliary uint64
}

// Total includes every journal record, regardless of its role.
func (n EntryCounts) Total() uint64 { return n.Primary + n.Auxiliary }

func (n *EntryCounts) add(other EntryCounts) {
	n.Primary += other.Primary
	n.Auxiliary += other.Auxiliary
}

// WriterConfig configures one stream.
type WriterConfig[T any] struct {
	// Dir is the dedicated directory for one stream, normally StreamDir(namespace, owner).
	Dir string
	// Source is the prefix of this stream's journal filenames.
	Source string
	// Policy is the stream's retention and rotation policy.
	Policy Policy
	// RetentionScope selects an on-disk mode. The zero value is owner-wide.
	RetentionScope RetentionScope
	// UniqueOwnerRealtime keeps new journal timestamps above recovered entries
	// and durable cursor checkpoints across restarts, retention and machine ID
	// changes. Readers must confirm a flush before issuing a paging cursor.
	// Requires OwnerRetention.
	// The encoder must also store its SetTimestamp realtime as
	// _SOURCE_REALTIME_TIMESTAMP. With MaxDuration, age and time-based rotation
	// use this source time.
	UniqueOwnerRealtime bool
	// Host supplies the machine and boot IDs. Required.
	Host Host
	// Encoder converts entries to fields. Required.
	Encoder Encoder[T]
	// QueueCapacity bounds queued entries; 0 means 10000. Size it from the producer's rate and entry size.
	QueueCapacity int
	// Name prefixes worker failure messages, such as "<Name> writer panic"; empty means "event journal".
	Name string
	// IsAuxiliary identifies records outside the producer's accepted event
	// count. By default all entries are primary. It must handle every queued
	// entry, including ones the worker discards without encoding.
	IsAuxiliary func(T) bool
	// OnFailure receives the first failure and the accepted entries that
	// were discarded or could not be confirmed. It MUST NOT block or call Close.
	OnFailure func(err error, lost EntryCounts)
}

// journalSink is the journal file layer the worker drives; tests replace it.
type journalSink interface {
	// A nil error means the entry was appended. Account for it before
	// running any pending maintenance, which may archive the file or fail.
	appendRaw(payloads [][]byte, binaryFields int, realtimeUsec, monotonicUsec int64) (maintenanceDue bool, err error)
	maintainAfterAppend() error
	sync() error
	sweepRetention() error
	filesInUse() bool
	close() error
	inspectRetention() (RetentionInventory, error)
	binaryFieldCount() uint64
}

type flushRequest struct {
	reply     chan error
	inventory *RetentionInventory
}

// Writer appends one stream's entries from a background worker. Write, Flush and Close are safe for concurrent use.
type Writer[T any] struct {
	sink    journalSink
	encoder Encoder[T]
	fields  Fields
	name    string

	queue   chan T
	flushCh chan flushRequest
	doneCh  chan struct{}
	// closeDone is closed when the first Close has closed the journal.
	closeDone chan struct{}
	closeErr  error // published by closing closeDone

	queueMu     sync.Mutex
	started     bool
	closed      bool
	failedErr   error
	failedMu    sync.Mutex
	isAuxiliary func(T) bool
	onFailure   func(error, EntryCounts)

	// The worker owns these until it has stopped.
	unsynced EntryCounts // pending in the active file
	lost     EntryCounts // failed entry and any unconfirmed or discarded records

	flushInterval time.Duration

	retentionSweepInterval time.Duration
	lastRetentionSweep     time.Time
}

// OpenWriter acquires the stream lease, opens the journal eagerly and returns a writer that is not started.
func OpenWriter[T any](ctx context.Context, cfg WriterConfig[T]) (*Writer[T], error) {
	return openWriter(ctx, cfg, sinkOpen{mode: sdkjournal.LogOpenEager})
}

func openWriter[T any](ctx context.Context, cfg WriterConfig[T], opts sinkOpen) (*Writer[T], error) {
	if cfg.Encoder == nil {
		return nil, errors.New("eventjournal: nil encoder")
	}
	sink, err := openSink(ctx, cfg.Dir, cfg.Source, cfg.Policy, cfg.RetentionScope, cfg.Host, cfg.UniqueOwnerRealtime, opts)
	if err != nil {
		return nil, err
	}
	w := newWriter(sink, cfg)
	sink.onArchive = func() { w.unsynced = EntryCounts{} }
	return w, nil
}

func newWriter[T any](sink journalSink, cfg WriterConfig[T]) *Writer[T] {
	if sink == nil {
		panic("eventjournal: nil sink")
	}
	capacity := cfg.QueueCapacity
	if capacity <= 0 {
		capacity = defaultQueueCapacity
	}
	name := cfg.Name
	if name == "" {
		name = defaultWriterName
	}
	return &Writer[T]{
		sink:    sink,
		encoder: cfg.Encoder,
		name:    name,
		queue:   make(chan T, capacity),
		// Keep unbuffered: Flush must handshake with a live worker, not queue a
		// request that Close can strand after the worker exits.
		flushCh:                make(chan flushRequest),
		doneCh:                 make(chan struct{}),
		closeDone:              make(chan struct{}),
		flushInterval:          defaultFlushInterval,
		retentionSweepInterval: retentionSweepInterval(cfg.Policy),
		lastRetentionSweep:     time.Now(),
		isAuxiliary:            cfg.IsAuxiliary,
		onFailure:              cfg.OnFailure,
	}
}

// Start starts the worker. It is a no-op when already started.
func (w *Writer[T]) Start() error {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	if w.closed {
		return ErrClosed
	}
	if w.started {
		return nil
	}
	w.started = true
	go w.worker()
	return nil
}

func (w *Writer[T]) worker() {
	defer func() {
		if v := recover(); v != nil {
			// The sink may have panicked during a write or sync.
			// Do not call it again while unwinding.
			w.markUnconfirmed()
			w.stop(fmt.Errorf("%s writer panic: %v", w.name, v))
		}
		close(w.doneCh)
	}()

	ticker := time.NewTicker(w.flushInterval)
	defer ticker.Stop()

	// Entries are written as they arrive; the durable fsync is batched onto the
	// flushInterval ticker and the explicit Flush handshake.
	for {
		select {
		case entry, ok := <-w.queue:
			if !ok {
				// Close closed the queue and every entry has been written.
				if err := w.syncWritten(); err != nil {
					w.stop(err)
				}
				return
			}
			if err := w.writeOne(entry); err != nil {
				w.stop(err)
				return
			}

		case <-ticker.C:
			err := w.syncWritten()
			if err == nil {
				err = w.maybeSweepRetention(time.Now())
			}
			if err != nil {
				w.stop(err)
				return
			}

		case request := <-w.flushCh:
			err := w.drainForFlush(len(w.queue))
			if err == nil {
				err = w.syncWritten()
			}
			if err != nil {
				w.stop(err)
				request.reply <- err
				return
			}
			if request.inventory != nil {
				*request.inventory, err = w.sink.inspectRetention()
			}
			request.reply <- err
		}
	}
}

// syncWritten syncs the entries written since the last sync.
func (w *Writer[T]) syncWritten() error {
	if w.unsynced.Total() == 0 {
		return nil
	}
	if err := w.sink.sync(); err != nil {
		w.markUnconfirmed()
		return err
	}
	w.unsynced = EntryCounts{}
	return nil
}

func (w *Writer[T]) markUnconfirmed() {
	w.lost.add(w.unsynced)
	w.unsynced = EntryCounts{}
}

// stop records and reports the failure that ends the worker, and discards the queue.
func (w *Writer[T]) stop(err error) {
	// A rejected append can leave earlier entries writable. Confirm those
	// now. After a failed archive the SDK instead returns its stored error.
	if syncErr := w.syncWritten(); syncErr != nil && !errors.Is(err, syncErr) {
		err = errors.Join(err, syncErr)
	}
	w.queueMu.Lock() // Write checks for a failure under this lock, so the queue gets no more entries.
	first := w.recordFailure(err)
	w.queueMu.Unlock()
	w.discardQueue()
	if first {
		w.reportFailure(err)
	}
}

func (w *Writer[T]) count(entry T) EntryCounts {
	if w.isAuxiliary != nil && w.isAuxiliary(entry) {
		return EntryCounts{Auxiliary: 1}
	}
	return EntryCounts{Primary: 1}
}

func (w *Writer[T]) writeOne(entry T) error {
	w.lost = w.count(entry) // until the append succeeds, even if the encoder panics
	w.fields.Reset()
	if err := w.encoder.Encode(entry, &w.fields); err != nil {
		return err
	}
	if !w.fields.timeSet {
		return errMissingTimestamp
	}
	maintenanceDue, err := w.sink.appendRaw(
		w.fields.payloads,
		w.fields.binaryFields,
		w.fields.realtimeUsec,
		w.fields.monotonicUsec,
	)
	if err != nil {
		return err
	}
	w.unsynced.add(w.lost)
	w.lost = EntryCounts{}
	if maintenanceDue {
		return w.sink.maintainAfterAppend()
	}
	return nil
}

// retentionSweepInterval paces retention enforcement: half the age limit, between 1s and 1h, and no longer than
// the rotation duration; hourly for a size-only policy; never without a limit.
func retentionSweepInterval(p Policy) time.Duration {
	if p.MaxDuration <= 0 {
		if p.MaxSize == 0 {
			return 0
		}
		interval := maxRetentionSweepInterval
		if p.RotationDuration > 0 && p.RotationDuration < interval {
			interval = p.RotationDuration
		}
		return interval
	}

	interval := min(max(p.MaxDuration/2, minRetentionSweepInterval), maxRetentionSweepInterval)
	if p.RotationDuration > 0 && p.RotationDuration < interval {
		interval = p.RotationDuration
	}
	return interval
}

func (w *Writer[T]) maybeSweepRetention(now time.Time) error {
	interval := w.retentionSweepInterval
	if w.sink.filesInUse() && (interval <= 0 || interval > inUseRetryInterval) {
		interval = inUseRetryInterval
	}
	if interval <= 0 || now.Sub(w.lastRetentionSweep) < interval {
		return nil
	}
	w.lastRetentionSweep = now
	return w.sink.sweepRetention()
}

// drainForFlush writes the n entries queued when the worker took the Flush request. Entries written meanwhile wait
// for the next sync, so producers that keep the queue busy cannot hold Flush forever. The worker is the only
// receiver, so those n entries are still queued even if Close has closed the queue; the main loop then finishes.
func (w *Writer[T]) drainForFlush(n int) error {
	for range n {
		if err := w.writeOne(<-w.queue); err != nil {
			return err
		}
	}
	return nil
}

// No more writes can succeed, but Close may not have closed the queue yet.
func (w *Writer[T]) discardQueue() {
	for {
		select {
		case entry, ok := <-w.queue:
			if !ok {
				return
			}
			w.lost.add(w.count(entry))
		default:
			return
		}
	}
}

// Write enqueues entry without blocking. The writer keeps entry until the worker encodes it, so the caller MUST NOT
// mutate it after a successful Write.
func (w *Writer[T]) Write(entry T) error {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()

	if w.closed {
		return ErrClosed
	}
	if !w.started {
		return ErrNotStarted
	}
	if err := w.failure(); err != nil {
		return err
	}

	select {
	case w.queue <- entry:
		return nil
	default:
		return ErrQueueFull
	}
}

// BinaryEncodedFields returns how many written values (MESSAGE excluded) the journal stored in binary form.
func (w *Writer[T]) BinaryEncodedFields() uint64 {
	return w.sink.binaryFieldCount()
}

// Flush writes and syncs to disk every entry whose Write returned before the call. Entries written meanwhile may wait
// for the next sync, so steady writes cannot delay Flush indefinitely. When Close runs concurrently, Close writes and
// syncs the entries, and Flush returns nil, ErrClosed or the stream's failure.
func (w *Writer[T]) Flush() error { return w.flush(nil) }

// RetentionInventory flushes accepted entries and inspects a stream configured
// with OwnerRetention on the writer goroutine, between appends and rotations.
func (w *Writer[T]) RetentionInventory() (RetentionInventory, error) {
	var inventory RetentionInventory
	err := w.flush(&inventory)
	return inventory, err
}

func (w *Writer[T]) flush(inventory *RetentionInventory) error {
	w.queueMu.Lock()
	closed, started := w.closed, w.started
	w.queueMu.Unlock()
	if closed {
		return ErrClosed
	}
	if !started {
		return ErrNotStarted
	}
	if err := w.failure(); err != nil {
		return err
	}

	// The handshake runs without queueMu, so Write never waits for the worker.
	replyCh := make(chan error, 1)
	select {
	case w.flushCh <- flushRequest{reply: replyCh, inventory: inventory}:
	case <-w.doneCh:
		return w.stoppedErr()
	}
	// A worker that panics while draining for this Flush exits without replying.
	select {
	case err := <-replyCh:
		return err
	case <-w.doneCh:
		// The worker replies before it exits, so a sent reply is visible here.
		select {
		case err := <-replyCh:
			return err
		default:
			return w.stoppedErr()
		}
	}
}

// stoppedErr explains a worker that exited: its failure, or ErrClosed, because only Close stops a healthy worker.
func (w *Writer[T]) stoppedErr() error {
	if err := w.failure(); err != nil {
		return err
	}
	return ErrClosed
}

// Close writes the queued entries, syncs and closes the journal. It returns the first worker failure, if any. Later
// calls wait for shutdown and return the same result, including any close errors.
func (w *Writer[T]) Close() error {
	w.queueMu.Lock()
	if w.closed {
		w.queueMu.Unlock()
		<-w.closeDone
		return w.closeErr
	}
	w.closed = true
	started := w.started
	if started {
		close(w.queue)
	}
	w.queueMu.Unlock()
	defer close(w.closeDone)

	if started {
		<-w.doneCh
	}

	w.closeErr = w.failure()
	if err := w.sink.close(); err != nil {
		if w.closeErr != nil {
			w.closeErr = errors.Join(w.closeErr, err)
		} else {
			w.closeErr = err
		}
		if w.recordFailure(err) {
			w.reportFailure(err)
		}
	}
	return w.closeErr
}

func (w *Writer[T]) failure() error {
	w.failedMu.Lock()
	defer w.failedMu.Unlock()
	return w.failedErr
}

// recordFailure keeps the first failure and reports whether this is it.
func (w *Writer[T]) recordFailure(err error) bool {
	w.failedMu.Lock()
	defer w.failedMu.Unlock()
	if w.failedErr != nil {
		return false
	}
	w.failedErr = err
	return true
}

func (w *Writer[T]) reportFailure(err error) {
	if w.onFailure != nil {
		w.onFailure(err, w.lost)
	}
}
