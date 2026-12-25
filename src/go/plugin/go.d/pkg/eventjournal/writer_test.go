// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testEvent is the entry type of the writer tests.
type testEvent struct {
	message  string
	kind     string
	realtime int64
	noTime   bool
	err      error
	panicMsg string
}

type testEncoder struct{}

func (testEncoder) Encode(e *testEvent, f *Fields) error {
	if e.panicMsg != "" {
		panic(e.panicMsg)
	}
	if e.err != nil {
		return e.err
	}
	if !e.noTime {
		f.SetTimestamp(e.realtime, 1000)
	}
	f.AddString("MESSAGE", e.message)
	f.AddString("EVENT_KIND", e.kind)
	return nil
}

func newTestEvent(message string) *testEvent {
	return &testEvent{
		message:  message,
		kind:     "test",
		realtime: time.Now().UnixMicro(),
	}
}

type discardSink struct{}

func (discardSink) appendRaw([][]byte, int, int64, int64) (bool, error) { return false, nil }
func (discardSink) maintainAfterAppend() error                          { return nil }
func (discardSink) sync() error                                         { return nil }
func (discardSink) sweepRetention() error                               { return nil }
func (discardSink) filesInUse() bool                                    { return false }
func (discardSink) close() error                                        { return nil }
func (discardSink) inspectRetention() (RetentionInventory, error) {
	return RetentionInventory{}, nil
}
func (discardSink) binaryFieldCount() uint64 { return 0 }

type recordedEntry struct {
	payloads     []string
	binaryFields int
	realtime     int64
	monotonic    int64
}

// recordingSink records written entries and sink calls.
type recordingSink struct {
	mu      sync.Mutex
	entries []recordedEntry
	syncs   int
	sweeps  int
	closes  int
	inUse   bool
}

func (s *recordingSink) appendRaw(payloads [][]byte, binaryFields int, realtime, monotonic int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = append(s.entries, recordedEntry{
		payloads:     payloadStrings(payloads),
		binaryFields: binaryFields,
		realtime:     realtime,
		monotonic:    monotonic,
	})
	return false, nil
}

func (s *recordingSink) maintainAfterAppend() error { return nil }

func (s *recordingSink) sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncs++
	return nil
}

func (s *recordingSink) sweepRetention() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweeps++
	return nil
}

func (s *recordingSink) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	return nil
}

func (s *recordingSink) filesInUse() bool { return s.inUse }

func (*recordingSink) inspectRetention() (RetentionInventory, error) {
	return RetentionInventory{}, nil
}
func (s *recordingSink) binaryFieldCount() uint64 { return 0 }

func (s *recordingSink) snapshot() (entries []recordedEntry, syncs, sweeps, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]recordedEntry(nil), s.entries...), s.syncs, s.sweeps, s.closes
}

// blockingSink blocks appendRaw until release is closed, after signaling entered.
type blockingSink struct {
	discardSink
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (s *blockingSink) appendRaw([][]byte, int, int64, int64) (bool, error) {
	s.once.Do(func() { close(s.entered) })
	<-s.release
	return false, nil
}

// gatedSink counts writes and syncs. The write of each gated entry index reports the index on entered, waits for its
// gate and returns writeErr.
type gatedSink struct {
	discardSink
	gates    map[int]chan struct{}
	entered  chan int
	writeErr error
	syncErr  error
	closeErr error

	mu           sync.Mutex
	writes       int
	syncedWrites int
	closes       int
}

func (s *gatedSink) appendRaw([][]byte, int, int64, int64) (bool, error) {
	s.mu.Lock()
	idx := s.writes
	s.writes++
	s.mu.Unlock()
	if gate, ok := s.gates[idx]; ok {
		s.entered <- idx
		<-gate
		return false, s.writeErr
	}
	return false, nil
}

func (s *gatedSink) sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncedWrites = s.writes
	return s.syncErr
}

func (s *gatedSink) close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes++
	return s.closeErr
}

func newTestWriter(sink journalSink, cfg WriterConfig[*testEvent]) *Writer[*testEvent] {
	cfg.Encoder = testEncoder{}
	return newWriter(sink, cfg)
}

func TestWriterLifecycle(t *testing.T) {
	writer := newTestWriter(discardSink{}, WriterConfig[*testEvent]{
		QueueCapacity: 1,
	})

	assert.ErrorIs(t, writer.Write(newTestEvent("early")), ErrNotStarted)
	assert.ErrorIs(t, writer.Flush(), ErrNotStarted)
	require.NoError(t, writer.Close())
	assert.ErrorIs(t, writer.Start(), ErrClosed)
	assert.ErrorIs(t, writer.Write(newTestEvent("late")), ErrClosed)
	assert.ErrorIs(t, writer.Flush(), ErrClosed)
	assert.NoError(t, writer.Close())
}

func TestWriterWritesEntriesInOrder(t *testing.T) {
	sink := &recordingSink{}
	writer := newTestWriter(sink, WriterConfig[*testEvent]{})
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Start(), "a second Start is a no-op")

	require.NoError(t, writer.Write(&testEvent{
		message:  "first",
		kind:     "a",
		realtime: 10,
	}))
	require.NoError(t, writer.Write(&testEvent{
		message:  "second\nline",
		kind:     "b\nFAKE=1",
		realtime: 20,
	}))
	require.NoError(t, writer.Flush())

	entries, syncs, _, _ := sink.snapshot()
	assert.Equal(t, []recordedEntry{
		{payloads: []string{"MESSAGE=first", "EVENT_KIND=a"}, realtime: 10, monotonic: 1000},
		{
			payloads:     []string{"MESSAGE=second\nline", "EVENT_KIND=b\nFAKE=1"},
			binaryFields: 1,
			realtime:     20,
			monotonic:    1000,
		},
	}, entries)
	assert.Equal(t, 1, syncs)

	require.NoError(t, writer.Write(&testEvent{
		message:  "third",
		kind:     "c",
		realtime: 30,
	}))
	require.NoError(t, writer.Close())

	entries, syncs, _, closes := sink.snapshot()
	assert.Len(t, entries, 3, "Close writes queued entries")
	assert.Equal(t, 2, syncs, "Close syncs written entries")
	assert.Equal(t, 1, closes)
}

func TestWriterQueueFull(t *testing.T) {
	sink := &blockingSink{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	writer := newTestWriter(sink, WriterConfig[*testEvent]{
		QueueCapacity: 1,
	})
	require.NoError(t, writer.Start())

	require.NoError(t, writer.Write(newTestEvent("in the worker")))
	<-sink.entered
	require.NoError(t, writer.Write(newTestEvent("queued")))
	assert.ErrorIs(t, writer.Write(newTestEvent("rejected")), ErrQueueFull)

	close(sink.release)
	require.NoError(t, writer.Close())
}

func TestWriterConcurrentWriteCloseDoesNotPanic(t *testing.T) {
	for range 50 {
		writer := newTestWriter(discardSink{}, WriterConfig[*testEvent]{
			QueueCapacity: 2,
		})
		require.NoError(t, writer.Start())
		start := make(chan struct{})
		done := make(chan struct{})

		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				for {
					err := writer.Write(newTestEvent("concurrent"))
					if err != nil && !errors.Is(err, ErrQueueFull) {
						return
					}
				}
			})
		}

		close(start)
		time.Sleep(time.Millisecond)
		require.NoError(t, writer.Close())

		go func() {
			wg.Wait()
			close(done)
		}()

		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("writer goroutines did not stop after Close")
		}
	}
}

// TestWriterCloseDuringFlushDrain closes the writer while the worker drains the queue for a Flush. The worker MUST
// finish as for a plain Close: every entry written and synced, no failure.
func TestWriterCloseDuringFlushDrain(t *testing.T) {
	const entries = 100
	first, last := make(chan struct{}), make(chan struct{})
	var releaseFirst, releaseLast sync.Once
	release := func() {
		releaseFirst.Do(func() { close(first) })
		releaseLast.Do(func() { close(last) })
	}
	t.Cleanup(release)

	sink := &gatedSink{
		gates:   map[int]chan struct{}{0: first, entries - 1: last},
		entered: make(chan int, 2),
	}
	var mu sync.Mutex
	var reported []error
	writer := newTestWriter(sink, WriterConfig[*testEvent]{
		OnFailure: func(err error, _ EntryCounts) {
			mu.Lock()
			defer mu.Unlock()
			reported = append(reported, err)
		},
	})
	require.NoError(t, writer.Start())

	require.NoError(t, writer.Write(newTestEvent("first")))
	requireEntered(t, sink.entered, 0)
	for range entries - 1 {
		require.NoError(t, writer.Write(newTestEvent("queued")))
	}

	flushErr := make(chan error, 1)
	go func() { flushErr <- writer.Flush() }()
	// Give Flush time to wait for the worker. With entries still queued, the worker almost surely takes the request
	// before the last entry, so the Flush drain writes that entry.
	time.Sleep(10 * time.Millisecond)
	releaseFirst.Do(func() { close(first) })
	requireEntered(t, sink.entered, entries-1)

	closeErr := make(chan error, 1)
	go func() { closeErr <- writer.Close() }()
	require.Eventually(t, func() bool {
		writer.queueMu.Lock()
		defer writer.queueMu.Unlock()
		return writer.closed
	}, time.Second, time.Millisecond, "Close closes the queue")
	releaseLast.Do(func() { close(last) })

	require.NoError(t, <-closeErr)
	if err := <-flushErr; err != nil {
		require.ErrorIs(t, err, ErrClosed, "a Flush that loses the race to Close")
	}

	mu.Lock()
	assert.Empty(t, reported, "no failure")
	mu.Unlock()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	assert.Equal(t, entries, sink.writes)
	assert.Equal(t, entries, sink.syncedWrites, "the last entry is synced")
	assert.Equal(t, 1, sink.closes)
}

// TestWriterSecondCloseWaitsForFirst calls Close again while the first Close waits for a worker that is still
// writing. The second call MUST wait until the journal is closed and return the same failure.
// refillingSink queues one new entry for every entry it writes, so the queue never runs empty: producers keep up
// with the worker. It stops refilling once the test calls stop, or after maxWrites as a safety limit.
type refillingSink struct {
	discardSink
	writer    *Writer[*testEvent]
	maxWrites int

	mu                sync.Mutex
	writes            int
	stopped           bool
	synced            bool
	writesAtFirstSync int
}

func (s *refillingSink) appendRaw([][]byte, int, int64, int64) (bool, error) {
	s.mu.Lock()
	s.writes++
	refill := !s.stopped && s.writes < s.maxWrites
	s.mu.Unlock()
	if refill {
		_ = s.writer.Write(newTestEvent("refill"))
	}
	return false, nil
}

func (s *refillingSink) sync() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.synced {
		s.synced = true
		s.writesAtFirstSync = s.writes
	}
	return nil
}

func (s *refillingSink) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
}

func TestWriterFlushUnderSustainedWrites(t *testing.T) {
	const maxWrites = 100_000
	sink := &refillingSink{maxWrites: maxWrites}
	writer := newTestWriter(sink, WriterConfig[*testEvent]{})
	sink.writer = writer
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(newTestEvent("first")))

	require.NoError(t, writer.Flush())
	sink.stop()
	require.NoError(t, writer.Close())

	sink.mu.Lock()
	defer sink.mu.Unlock()
	assert.Less(t, sink.writesAtFirstSync, maxWrites, "Flush syncs while producers keep writing")
}

func TestWriterSecondCloseWaitsForFirst(t *testing.T) {
	writeErr := errors.New("write failed")
	closeErr := errors.New("archive failed")
	gate := make(chan struct{})
	var releaseGate sync.Once
	t.Cleanup(func() { releaseGate.Do(func() { close(gate) }) })

	sink := &gatedSink{
		gates:    map[int]chan struct{}{0: gate},
		entered:  make(chan int, 1),
		writeErr: writeErr,
		closeErr: closeErr,
	}
	writer := newTestWriter(sink, WriterConfig[*testEvent]{})
	require.NoError(t, writer.Start())
	require.NoError(t, writer.Write(newTestEvent("held")))
	requireEntered(t, sink.entered, 0)

	firstErr := make(chan error, 1)
	go func() { firstErr <- writer.Close() }()
	require.Eventually(t, func() bool {
		writer.queueMu.Lock()
		defer writer.queueMu.Unlock()
		return writer.closed
	}, time.Second, time.Millisecond, "the first Close closes the queue")

	secondErr := make(chan error, 1)
	go func() { secondErr <- writer.Close() }()
	select {
	case err := <-secondErr:
		t.Fatalf("the second Close returned %v before the journal was closed", err)
	case <-time.After(20 * time.Millisecond):
	}

	releaseGate.Do(func() { close(gate) })
	first, second := <-firstErr, <-secondErr
	require.ErrorIs(t, first, writeErr)
	require.ErrorIs(t, first, closeErr)
	require.Same(t, first, second)
	require.Same(t, first, writer.Close())
	sink.mu.Lock()
	defer sink.mu.Unlock()
	assert.Equal(t, 1, sink.closes)
}

func requireEntered(t *testing.T, entered <-chan int, want int) {
	t.Helper()
	select {
	case got := <-entered:
		require.Equal(t, want, got)
	case <-time.After(time.Second):
		t.Fatalf("the worker did not reach entry %d", want)
	}
}

func TestWriterWorkerFailure(t *testing.T) {
	encodeErr := errors.New("encode failed")

	tests := map[string]struct {
		name    string
		event   *testEvent
		wantErr string
		wantIs  error
	}{
		"encoder error": {
			event: &testEvent{
				err: encodeErr,
			},
			wantErr: "encode failed",
			wantIs:  encodeErr,
		},
		"missing timestamp": {
			event: &testEvent{
				message: "no time",
				noTime:  true,
			},
			wantErr: "entry timestamp is not set",
			wantIs:  errMissingTimestamp,
		},
		"negative timestamp": {
			event: &testEvent{
				message:  "old",
				realtime: -1,
			},
			wantErr: "negative timestamp",
			wantIs:  errNegativeTimestamp,
		},
		"panic with a name": {
			name: "test journal",
			event: &testEvent{
				panicMsg: "boom",
			},
			wantErr: "test journal writer panic: boom",
		},
		"panic with the default name": {
			event: &testEvent{
				panicMsg: "boom",
			},
			wantErr: "event journal writer panic: boom",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			var reported []error
			var reportedLost uint64
			sink := negativeTimestampSink{}
			writer := newTestWriter(sink, WriterConfig[*testEvent]{
				Name: tc.name,
				OnFailure: func(err error, lost EntryCounts) {
					mu.Lock()
					defer mu.Unlock()
					reported = append(reported, err)
					reportedLost = lost.Total()
				},
			})
			require.NoError(t, writer.Start())
			require.NoError(t, writer.Write(tc.event))

			flushErr := writer.Flush()
			assert.EqualError(t, flushErr, tc.wantErr)
			assert.EqualError(t, writer.Write(newTestEvent("after failure")), tc.wantErr)

			firstClose := writer.Close()
			assert.EqualError(t, firstClose, tc.wantErr)
			assert.EqualError(t, writer.Close(), tc.wantErr, "a second Close returns the failure again")
			if tc.wantIs != nil {
				assert.ErrorIs(t, firstClose, tc.wantIs)
			}

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, reported, 1, "OnFailure runs once")
			assert.EqualError(t, reported[0], tc.wantErr)
			assert.EqualValues(t, 1, reportedLost)
		})
	}
}

// Producers count the entries that Write accepted, so they have to learn which of them a failure lost.
func TestWriterReportsLostEntries(t *testing.T) {
	errDisk := errors.New("disk failed")
	bad := newTestEvent("bad")
	bad.err = errDisk
	good := newTestEvent("good")
	tests := map[string]struct {
		syncErr error
		entries []*testEvent
		stop    func(*Writer[*testEvent]) error
		want    uint64
	}{
		"the failed entry and the queue": {
			entries: []*testEvent{good, good, bad, good, good, good},
			stop:    (*Writer[*testEvent]).Close,
			want:    4,
		},
		"entries that a failed sync leaves uncertain": {
			syncErr: errDisk,
			entries: []*testEvent{good, good, good},
			stop:    (*Writer[*testEvent]).Close,
			want:    3,
		},
		"failure during a flush": {
			entries: []*testEvent{good, bad, good},
			stop:    (*Writer[*testEvent]).Flush,
			want:    2,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			failed := make(chan uint64, 1)
			gate := make(chan struct{})
			sink := &gatedSink{
				gates:   map[int]chan struct{}{0: gate},
				entered: make(chan int, 1),
				syncErr: test.syncErr,
			}
			writer := newTestWriter(sink, WriterConfig[*testEvent]{
				OnFailure: func(_ error, lost EntryCounts) { failed <- lost.Total() },
			})
			require.NoError(t, writer.Start())
			for _, entry := range test.entries { // The gate keeps the worker at the first one.
				require.NoError(t, writer.Write(entry))
			}
			stopped := make(chan error, 1)
			go func() { stopped <- test.stop(writer) }()
			requireEntered(t, sink.entered, 0)
			close(gate)
			require.ErrorIs(t, <-stopped, errDisk)
			assert.Equal(t, test.want, <-failed)
			_ = writer.Close()
			assert.Empty(t, failed)
		})
	}
}

// An entry must not get into the queue after the worker discarded it: nobody would count it.
func TestWriterCountsEntriesWrittenDuringFailure(t *testing.T) {
	for range 200 {
		var lost uint64
		writer := newTestWriter(discardSink{}, WriterConfig[*testEvent]{
			OnFailure: func(_ error, n EntryCounts) { lost = n.Total() },
		})
		require.NoError(t, writer.Start())
		bad := newTestEvent("bad")
		bad.err = errors.New("disk failed")
		require.NoError(t, writer.Write(bad))
		accepted := uint64(1)
		for writer.Write(newTestEvent("entry")) == nil {
			accepted++
		}
		require.Error(t, writer.Close())
		require.Equal(t, accepted, lost)
	}
}

// negativeTimestampSink applies the SDK sink's timestamp check without a journal.
type negativeTimestampSink struct{ discardSink }

func (negativeTimestampSink) appendRaw(_ [][]byte, _ int, realtime, monotonic int64) (bool, error) {
	if realtime < 0 || monotonic < 0 {
		return false, errNegativeTimestamp
	}
	return false, nil
}

func TestWriterSweepsRetention(t *testing.T) {
	sink := &recordingSink{}
	writer := newTestWriter(sink, WriterConfig[*testEvent]{
		Policy: Policy{
			MaxSize: testDefaultMaxSize,
		},
	})
	writer.flushInterval = 10 * time.Millisecond
	writer.retentionSweepInterval = 10 * time.Millisecond
	require.NoError(t, writer.Start())

	assert.Eventually(t, func() bool {
		_, _, sweeps, _ := sink.snapshot()
		return sweeps > 0
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, writer.Close())
}

func TestWriterRetriesFilesInUseSooner(t *testing.T) {
	for name, policy := range map[string]Policy{"hourly sweep": {MaxSize: testDefaultMaxSize}, "no sweep": {}} {
		t.Run(name, func(t *testing.T) {
			sink := &recordingSink{}
			writer := newTestWriter(sink, WriterConfig[*testEvent]{Policy: policy})
			next := writer.lastRetentionSweep.Add(inUseRetryInterval)

			require.NoError(t, writer.maybeSweepRetention(next))
			assert.Zero(t, sink.sweeps)
			sink.inUse = true
			require.NoError(t, writer.maybeSweepRetention(next.Add(-time.Second)))
			assert.Zero(t, sink.sweeps)
			require.NoError(t, writer.maybeSweepRetention(next))
			assert.Equal(t, 1, sink.sweeps)
		})
	}
}

func TestRetentionSweepInterval(t *testing.T) {
	tests := map[string]struct {
		policy Policy
		want   time.Duration
	}{
		"no retention": {
			policy: Policy{},
			want:   0,
		},
		"size only": {
			policy: Policy{
				MaxSize: testDefaultMaxSize,
			},
			want: maxRetentionSweepInterval,
		},
		"duration below minimum": {
			policy: Policy{
				MaxDuration: time.Second,
			},
			want: minRetentionSweepInterval,
		},
		"half the duration": {
			policy: Policy{
				MaxDuration: time.Hour,
			},
			want: 30 * time.Minute,
		},
		"duration capped": {
			policy: Policy{
				MaxDuration: 4 * maxRetentionSweepInterval,
			},
			want: maxRetentionSweepInterval,
		},
		"rotation duration caps size only": {
			policy: Policy{
				MaxSize:          testDefaultMaxSize,
				RotationDuration: 5 * time.Minute,
			},
			want: 5 * time.Minute,
		},
		"rotation duration caps duration": {
			policy: Policy{
				MaxDuration:      time.Hour,
				RotationDuration: 5 * time.Minute,
			},
			want: 5 * time.Minute,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, retentionSweepInterval(tc.policy))
		})
	}
}

// Fail only the next explicit sync. The SDK still performs the real archive
// and its sync while the worker is appending the second entry.
type failingSyncSink struct {
	journalSink
	err error
}

func (s failingSyncSink) sync() error { return s.err }

func TestWriterAccountsForArchiveSync(t *testing.T) {
	for name, tc := range retentionModes {
		t.Run(name, func(t *testing.T) {
			var reported uint64
			writer, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
				Dir:                 t.TempDir(),
				Source:              testSource,
				Policy:              Policy{RotationDuration: time.Minute},
				RetentionScope:      tc.scope,
				UniqueOwnerRealtime: tc.uniqueOwnerRealtime,
				Host:                newTestHost(),
				Encoder:             testEncoder{},
				OnFailure:           func(_ error, n EntryCounts) { reported = n.Total() },
			})
			require.NoError(t, err)
			errDisk := errors.New("active sync failed")
			writer.sink = failingSyncSink{writer.sink, errDisk}
			writer.flushInterval = time.Hour
			require.NoError(t, writer.Start())
			first := newTestEvent("archived")
			first.realtime -= int64(2 * time.Minute / time.Microsecond)
			require.NoError(t, writer.Write(first))
			require.NoError(t, writer.Write(newTestEvent("active")))
			require.ErrorIs(t, writer.Close(), errDisk)
			assert.EqualValues(t, 1, reported, "the archive was already synced")
		})
	}
}

func TestWriterReportsMixedLosses(t *testing.T) {
	diskErr := errors.New("sync failed")
	event, audit := newTestEvent("event"), newTestEvent("audit")
	audit.kind = "auxiliary"
	panicEntry := newTestEvent("panic")
	panicEntry.kind = "auxiliary"
	panicEntry.panicMsg = "encode"
	for name, tc := range map[string]struct {
		entries     []*testEvent
		failedWrite int
		syncErr     error
		want        EntryCounts
	}{
		"prior writes confirmed after rejected append": {
			entries:     []*testEvent{event, audit, event, audit, audit},
			failedWrite: 1,
			want: EntryCounts{
				Primary:   1,
				Auxiliary: 3,
			},
		},
		"failed append and failed sync of prior writes": {
			entries:     []*testEvent{event, audit, event, audit},
			failedWrite: 2,
			syncErr:     diskErr,
			want: EntryCounts{
				Primary:   2,
				Auxiliary: 2,
			},
		},
		"failed final sync": {
			entries:     []*testEvent{event, audit, audit},
			failedWrite: -1,
			syncErr:     diskErr,
			want: EntryCounts{
				Primary:   1,
				Auxiliary: 2,
			},
		},
		"panic and queue": {
			entries:     []*testEvent{panicEntry, event, audit},
			failedWrite: -1,
			want: EntryCounts{
				Primary:   1,
				Auxiliary: 2,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			gate := make(chan struct{})
			sink := &gatedSink{
				gates:    map[int]chan struct{}{tc.failedWrite: gate},
				entered:  make(chan int, 1),
				writeErr: diskErr,
				syncErr:  tc.syncErr,
			}
			close(gate)
			var lost EntryCounts
			writer := newTestWriter(sink, WriterConfig[*testEvent]{
				IsAuxiliary: func(e *testEvent) bool { return e.kind == "auxiliary" },
				OnFailure:   func(_ error, n EntryCounts) { lost = n },
			})
			writer.flushInterval = time.Hour
			// Hold the worker in its first encode until all Write calls succeed.
			ready := make(chan struct{})
			writer.encoder = waitingEncoder{ready}
			require.NoError(t, writer.Start())
			for _, e := range tc.entries {
				require.NoError(t, writer.Write(e))
			}
			close(ready)
			require.Error(t, writer.Close())
			require.Equal(t, tc.want, lost)
		})
	}
}

type waitingEncoder struct{ ready <-chan struct{} }

func (e waitingEncoder) Encode(entry *testEvent, fields *Fields) error {
	<-e.ready
	return testEncoder{}.Encode(entry, fields)
}
