// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

type testHost struct{}

func (testHost) MachineID() sdkjournal.UUID { return sdkjournal.UUID{1} }
func (testHost) BootID() sdkjournal.UUID    { return sdkjournal.UUID{2} }
func (testHost) MonotonicUsec() uint64      { return 1 }

type clock struct{ usec atomic.Int64 }

func newClock() *clock {
	c := &clock{}
	c.usec.Store(time.Now().Truncate(time.Second).UnixMicro())
	return c
}

func (c *clock) now() time.Time { return time.UnixMicro(c.usec.Load()) }
func (c *clock) step(d time.Duration) int64 {
	return c.usec.Add(d.Microseconds())
}

func startStore(t *testing.T, s *Store) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	var firstSample sync.Once
	now := s.now
	// Acknowledge Run's first clock sample before callers advance the
	// fake clock. Writer setup can intentionally block in these tests.
	s.now = func() time.Time {
		at := now()
		firstSample.Do(func() { close(started) })
		return at
	}
	go s.Run(ctx)
	stop := func() {
		cancel()
		deadline, done := context.WithTimeout(context.Background(), 3*time.Second)
		defer done()
		require.NoError(t, s.Finalize(deadline))
	}
	t.Cleanup(stop)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("recorder did not sample its start time")
	}
	return stop
}

func storeWithJournal(dir string, c *clock, capacity int) *Store {
	store := newStore(dir, c.now, capacity)
	store.open = openTestJournal(dir)
	return store
}

func openTestJournal(dir string) func(context.Context, eventjournal.Policy) (streamWriter, error) {
	return func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		writer, err := eventjournal.OpenWriter(ctx, eventjournal.WriterConfig[dns.Event]{
			Dir:           dir,
			Source:        Source,
			Policy:        policy,
			Host:          testHost{},
			Encoder:       encoder{},
			QueueCapacity: 32,
		})
		if err != nil {
			return nil, err
		}
		return writer, writer.Start()
	}
}

func testDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), Namespace, Owner)
}

func transaction(at int64, name string) dns.Event {
	return dns.Event{
		StartUsec:     at - 5,
		TimestampUsec: at,
		MonotonicUsec: uint64(at % int64(time.Hour/time.Microsecond)),
		LatencyUsec:   5,
		LatencyBucket: 2,
		Domain:        name,
		ServerIP:      [16]byte{192, 0, 2, 53},
		ClientIP:      [16]byte{198, 51, 100, 26},
		ClientPort:    24240,
		QueryType:     1,
		Protocol:      17,
		IPVersion:     4,
	}
}

func TestStreamDirectoryRetriesFailedNamespaceSync(t *testing.T) {
	dir := testDir(t)
	parent := filepath.Dir(dir)
	root := filepath.Dir(parent)
	failure := errors.New("namespace sync failed")
	ready, err := prepareStreamDir(dir, true, func(name string) error {
		if name == parent {
			return failure
		}
		return nil
	})
	require.ErrorIs(t, err, failure)
	require.False(t, ready)
	require.DirExists(t, dir)

	var synced []string
	ready, err = prepareStreamDir(dir, false, func(name string) error {
		synced = append(synced, name)
		return nil
	})
	require.NoError(t, err)
	require.True(t, ready)
	require.Equal(t, []string{root, parent}, synced)
}

func TestStoreReplacesOversizedLedgerAndResumesRecording(t *testing.T) {
	dir := testDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, stateName), make([]byte, maxStateSize+1), 0o600))
	c := newClock()
	store := storeWithJournal(dir, c, 8)
	startStore(t, store)
	start := c.now().UnixMicro()
	run := store.Begin(defaultPolicy())
	observed := c.step(time.Second)
	run.Record(transaction(observed, "recovered.example"))
	finish := c.step(time.Second)
	run.Checkpoint(finish, dns.Stats{})
	result := store.Coverage(t.Context(), start, finish)
	require.Equal(t, StateVerified, result.State)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 1, result.Retained.Rows)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), start-2, start-1).State)
	_, err := readLedger(dir)
	require.NoError(t, err)
}

func TestStoreOffDoesNotCreateHistory(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 4)
	startStore(t, s)
	now := c.now().UnixMicro()
	result := s.Coverage(t.Context(), now-60_000_000, now)
	assert.Equal(t, StateDisabled, result.State)
	assert.True(t, result.StreamAbsent)
	assert.Nil(t, result.Retained)
	_, err := os.Lstat(filepath.Dir(dir))
	assert.ErrorIs(t, err, fs.ErrNotExist)
}

func TestStoreRecordsTiedEventsAndQuietCoverageAcrossStopAndRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)

	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	observed := c.step(time.Second)
	run.Record(transaction(observed, "reply.example"))
	expired := transaction(observed, "unanswered.example")
	expired.TimedOut = true
	run.Record(expired)
	firstEnd := c.step(time.Second)
	run.Checkpoint(firstEnd, dns.Stats{})

	full := s.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateVerified, full.State)
	require.NotNil(t, full.Retained)
	assert.Equal(t, uint64(2), full.Retained.Rows)
	assert.Equal(t, observed, full.Retained.FirstObservedUsec)
	assert.Equal(t, observed, full.Retained.LastObservedUsec)
	assert.Equal(t, observed+1, full.Retained.LastJournalUsec)

	quietEnd := c.step(time.Second)
	run.Checkpoint(quietEnd, dns.Stats{})
	quiet := s.Coverage(t.Context(), firstEnd, quietEnd)
	assert.Equal(t, StateVerified, quiet.State)
	require.NotNil(t, quiet.Retained)
	assert.Equal(t, observed, quiet.Retained.LastObservedUsec)

	run.End()
	end := c.step(time.Second)
	off := s.Coverage(t.Context(), quietEnd, end)
	assert.Equal(t, StateDisabled, off.State)
	assert.False(t, off.Recording)
	stop()

	restartedAt := c.step(time.Second)
	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	retained := restarted.Coverage(t.Context(), firstEnd, quietEnd)
	require.Equal(t, StateVerified, retained.State)
	require.NotNil(t, retained.Retained)
	assert.Equal(t, uint64(2), retained.Retained.Rows)
	assert.Equal(t, observed, retained.Retained.FirstObservedUsec)
	assert.Equal(t, observed, retained.Retained.LastObservedUsec)
	downtime := restarted.Coverage(t.Context(), end, restartedAt)
	assert.Equal(t, StateUnknown, downtime.State)

	inventory, err := sdkjournal.InspectRootRetention(dir, Source)
	require.NoError(t, err)
	for _, f := range inventory.Files {
		info, err := os.Stat(f.Path)
		require.NoError(t, err)
		assert.Zero(t, info.Mode().Perm()&0o037)
		if f.Entries > 0 {
			checkRows(t, f.Path)
		}
	}
	info, err := os.Stat(filepath.Join(dir, stateName))
	require.NoError(t, err)
	assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
}

func checkRows(t *testing.T, path string) {
	t.Helper()
	reader, err := sdkjournal.OpenFile(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = reader.Close() })
	require.NoError(t, reader.Next())
	reply, err := reader.GetEntry()
	require.NoError(t, err)
	assert.Equal(t, "0", string(reply.Fields[FieldAnswerCount]))
	assert.Equal(t, "NOERROR", string(reply.Fields[FieldRCode]))
	assert.Equal(t, "false", string(reply.Fields[FieldTruncated]))
	assert.Equal(t, "reply.example", string(reply.Fields[FieldQueryName]))
	assert.Equal(t, "5–8 µs", string(reply.Fields[FieldLatencyBand]))

	require.NoError(t, reader.Next())
	expired, err := reader.GetEntry()
	require.NoError(t, err)
	assert.Equal(t, "unanswered.example", string(expired.Fields[FieldQueryName]))
	assert.Equal(t, "unanswered", string(expired.Fields[FieldOutcome]))
	for _, field := range []string{FieldAnswerCount, FieldRCode, FieldTruncated, FieldLatency, FieldLatencyBand} {
		assert.NotContains(t, expired.Fields, field)
	}
}

func TestStoreOpenStallAndRecoveryAreIsolatedFromCapture(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 2)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	var attempts atomic.Int64
	openReal := s.open
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		if attempts.Add(1) == 1 {
			close(entered)
			<-unblock
			return nil, errors.New("test disk unavailable")
		}
		return openReal(ctx, policy)
	}
	startStore(t, s)
	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("first writer open did not enter the test stall")
	}
	captureDone := make(chan struct{})
	go func() {
		defer close(captureDone)
		for i := range 12 {
			run.Record(transaction(c.step(time.Microsecond), fmt.Sprintf("q%d.example", i)))
		}
	}()
	select {
	case <-captureDone:
	case <-time.After(2 * time.Second):
		t.Fatal("capture submissions blocked on first writer open")
	}
	busy := s.Coverage(t.Context(), start, c.now().UnixMicro())
	assert.Equal(t, StateUnknown, busy.State)
	assert.Equal(t, ReasonRecorderBusy, busy.Reason)
	close(unblock)

	_ = s.Coverage(t.Context(), start, c.now().UnixMicro())
	beforeRecovery := c.step(time.Second)
	run.Checkpoint(beforeRecovery, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	failed := s.Coverage(t.Context(), start, beforeRecovery)
	require.Equal(t, StatePartial, failed.State)
	require.Len(t, failed.Intervals, 1)
	assert.Equal(t, Losses{SocketDrops: 3, PendingSkips: 2, QueueRejected: 10, RecorderRejected: 2}, failed.Intervals[0].Losses)

	recoveredAt := c.step(retryInterval + time.Second)
	run.Record(transaction(recoveredAt, "recovered.example"))
	finish := c.step(time.Second)
	run.Checkpoint(finish, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	recovered := s.Coverage(t.Context(), beforeRecovery, finish)
	require.Equal(t, StateUnknown, recovered.State)
	assert.Equal(t, ReasonStorage, recovered.Reason)
	require.NotNil(t, recovered.Retained)
	assert.Equal(t, uint64(1), recovered.Retained.Rows)
	assert.Equal(t, recoveredAt, recovered.Retained.FirstObservedUsec)
	healthyEnd := c.step(time.Second)
	run.Checkpoint(healthyEnd, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	assert.Equal(t, StateVerified, s.Coverage(t.Context(), finish, healthyEnd).State)
}

func TestStoreClockOverlapDoesNotClaimExactObservedBounds(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	newer := c.step(time.Second)
	run.Record(transaction(newer, "first.example"))
	checkedAt := c.step(time.Second)
	run.Checkpoint(checkedAt, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, checkedAt).State)

	older := start + 300_000
	run.Record(transaction(older, "late-deadline.example"))
	finish := c.step(time.Second)
	run.Checkpoint(finish, dns.Stats{})
	result := s.Coverage(t.Context(), start, checkedAt)
	assert.Equal(t, StatePartial, result.State)
	assert.Equal(t, ReasonIncomplete, result.Reason)
	require.Len(t, result.Intervals, 2)
	assert.Equal(t, StateVerified, result.Intervals[0].State)
	assert.Equal(t, older, result.Intervals[0].BeforeUsec)
	assert.Equal(t, StateUnknown, result.Intervals[1].State)
	assert.Equal(t, ReasonClockOverlap, result.Intervals[1].Reason)
	require.NotNil(t, result.Retained)
	assert.Equal(t, uint64(2), result.Retained.Rows)
	assert.Zero(t, result.Retained.FirstObservedUsec)
	assert.Zero(t, result.Retained.LastObservedUsec)
}

func TestStoreAgeRetentionContinuesWhileDisabledAndAfterRestart(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)
	agePolicy := defaultPolicy()
	agePolicy.MaxDuration = 2 * time.Second

	start := c.now().UnixMicro()
	run := s.Begin(agePolicy)
	at := c.step(time.Microsecond)
	run.Record(transaction(at, "ages-out.example"))
	end := c.step(time.Microsecond)
	run.Checkpoint(end, dns.Stats{})
	current := s.Coverage(t.Context(), start, end)
	require.Equal(t, StateVerified, current.State)
	run.End()

	expired := func(s *Store) {
		t.Helper()
		result := s.Coverage(t.Context(), at, at+1)
		require.Equal(t, StateExpired, result.State)
		require.NotNil(t, result.Retained)
		assert.Zero(t, result.Retained.Rows)
		assert.False(t, result.Recording)
	}
	require.Eventually(t, func() bool {
		result := s.Coverage(t.Context(), at, at+1)
		return result.State == StateExpired
	}, 8*time.Second, 100*time.Millisecond)
	expired(s)
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	expired(restarted)
	persisted, err := readLedger(dir)
	require.NoError(t, err)
	assert.Equal(t, agePolicy, persisted.Policy)
}

func TestStoreByteRetentionPrecedesConfiguredAge(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 64)
	startStore(t, s)
	sizePolicy := defaultPolicy()
	sizePolicy.MaxSize = 8 << 20
	sizePolicy.RotationSize = 128 << 10
	sizePolicy.RotationDuration = time.Second

	start := c.now().UnixMicro()
	run := s.Begin(sizePolicy)
	first := c.step(time.Second)
	run.Record(transaction(first, "old.example"))
	firstCheckpoint := c.step(time.Microsecond)
	run.Checkpoint(firstCheckpoint, dns.Stats{})
	initial := s.Coverage(t.Context(), start, firstCheckpoint)
	require.Equal(t, StateVerified, initial.State)
	require.NotNil(t, initial.Retained)
	require.Equal(t, uint64(1), initial.Retained.Rows)

	for i := range 12 {
		at := c.step(time.Second)
		run.Record(transaction(at, fmt.Sprintf("rotation-%d.example", i)))
	}
	last := c.now().UnixMicro()
	end := c.step(time.Microsecond)
	run.Checkpoint(end, dns.Stats{})

	expired := s.Coverage(t.Context(), first, first+1)
	assert.Equal(t, StateExpired, expired.State)
	current := s.Coverage(t.Context(), last, end)
	require.Equal(t, StateVerified, current.State)
	require.NotNil(t, current.Retained)
	assert.Equal(t, last, current.Retained.LastObservedUsec)
	assert.Less(t, current.Retained.Rows, uint64(13))
	assert.LessOrEqual(t, current.Retained.Bytes, sizePolicy.MaxSize)
}

type failInventoryAfterWrite struct {
	streamWriter
	written bool
}

func (f *failInventoryAfterWrite) Write(e dns.Event) error {
	f.written = true
	return f.streamWriter.Write(e)
}

func (f *failInventoryAfterWrite) RetentionInventory() (eventjournal.RetentionInventory, error) {
	if f.written {
		_ = f.streamWriter.Flush()
		return eventjournal.RetentionInventory{}, errors.New("test durability unconfirmed")
	}
	return f.streamWriter.RetentionInventory()
}

func TestStoreAmbiguousWriteIsNotRetried(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	openReal := s.open
	opens := 0
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		writer, err := openReal(ctx, policy)
		opens++
		if err == nil && opens == 1 {
			return &failInventoryAfterWrite{streamWriter: writer}, nil
		}
		return writer, err
	}
	stop := startStore(t, s)

	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	observed := c.step(time.Second)
	run.Record(transaction(observed, "in-doubt.example"))
	firstEnd := c.step(time.Second)
	run.Checkpoint(firstEnd, dns.Stats{})
	uncertain := s.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateUnknown, uncertain.State)
	require.Equal(t, ReasonUncertainWrites, uncertain.Reason)
	require.Len(t, uncertain.Intervals, 1)
	assert.Equal(t, uint64(1), uncertain.Intervals[0].Losses.UncertainWrites)

	newEvent := c.step(retryInterval + time.Second)
	run.Record(transaction(newEvent, "healthy.example"))
	finish := c.step(time.Second)
	run.Checkpoint(finish, dns.Stats{})
	recovered := s.Coverage(t.Context(), firstEnd, finish)
	require.Equal(t, StateUnknown, recovered.State)
	assert.Equal(t, ReasonStorage, recovered.Reason)
	require.NotNil(t, recovered.Retained)
	assert.Equal(t, uint64(2), recovered.Retained.Rows)
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	uncertain = restarted.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateUnknown, uncertain.State)
	assert.Equal(t, ReasonUncertainWrites, uncertain.Reason)
	require.Len(t, uncertain.Intervals, 1)
	assert.Equal(t, uint64(1), uncertain.Intervals[0].Losses.UncertainWrites)
}

func TestStoreQuietRecoveryDoesNotVerifyAStorageOutage(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	openReal := s.open
	opened := make(chan struct{})
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		select {
		case <-opened:
			return openReal(ctx, policy)
		default:
			close(opened)
			return nil, errors.New("test disk unavailable")
		}
	}
	startStore(t, s)
	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	_ = s.Coverage(t.Context(), start-1, start)
	select {
	case <-opened:
	case <-time.After(2 * time.Second):
		t.Fatal("first writer open did not fail as expected")
	}

	end := c.step(retryInterval + time.Second)
	run.Checkpoint(end, dns.Stats{})
	interrupted := s.Coverage(t.Context(), start, end)
	assert.Equal(t, StateUnknown, interrupted.State)
	assert.Equal(t, ReasonStorage, interrupted.Reason)
	nextEnd := c.step(time.Second)
	run.Checkpoint(nextEnd, dns.Stats{})
	quiet := s.Coverage(t.Context(), end, nextEnd)
	assert.Equal(t, StateVerified, quiet.State)
}

func TestStoreCrashLeavesUncheckpointedTimeUnknown(t *testing.T) {
	const (
		childDir  = "NETDATA_TEST_DNS_HISTORY_CRASH_DIR"
		childTime = "NETDATA_TEST_DNS_HISTORY_CRASH_USEC"
	)

	policy := defaultPolicy()
	policy.MaxSize = 8 << 20
	policy.RotationSize = 128 << 10
	policy.RotationDuration = 10 * time.Second

	if dir := os.Getenv(childDir); dir != "" {
		c := newClock()
		start, err := strconv.ParseInt(os.Getenv(childTime), 10, 64)
		require.NoError(t, err)
		c.usec.Store(start)
		s := storeWithJournal(dir, c, 8)
		startStore(t, s)
		run := s.Begin(policy)
		run.Record(transaction(c.step(time.Second), "verified.example"))
		checkpoint := c.step(time.Second)
		run.Checkpoint(checkpoint, dns.Stats{})
		require.Equal(t, StateVerified, s.Coverage(t.Context(), start, checkpoint).State)

		at := c.step(time.Second)
		run.Record(transaction(at, "uncheckpointed.example"))
		result := s.Coverage(t.Context(), at, at+1)
		require.NotNil(t, result.Retained)
		require.Equal(t, uint64(2), result.Retained.Rows)
		os.Exit(0) // Simulate process loss with no job cleanup or writer close.
	}

	dir := testDir(t)
	c := newClock()
	start := c.now().UnixMicro()
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStoreCrashLeavesUncheckpointedTimeUnknown$")
	cmd.Env = append(os.Environ(), childDir+"="+dir, childTime+"="+strconv.FormatInt(start, 10))
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)

	before := c.step(4 * time.Second)
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	checkpoint := start + (2 * time.Second).Microseconds()
	verified := s.Coverage(t.Context(), start, checkpoint)
	require.Equal(t, StateVerified, verified.State)
	require.NotNil(t, verified.Retained)
	assert.Equal(t, uint64(2), verified.Retained.Rows)
	assert.Zero(t, verified.Retained.LastObservedUsec)

	unknown := s.Coverage(t.Context(), checkpoint, before)
	assert.Equal(t, StateUnknown, unknown.State)

	run := s.Begin(policy)
	latest := c.step(10 * time.Second)
	run.Record(transaction(latest, "after-crash-rotation.example"))
	end := c.step(time.Microsecond)
	run.Checkpoint(end, dns.Stats{})
	current := s.Coverage(t.Context(), latest, end)
	require.NotNil(t, current.Retained)
	assert.Equal(t, uint64(1), current.Retained.Rows)
	assert.Equal(t, latest, current.Retained.FirstObservedUsec)
}

func TestStoreCheckpointCannotVerifyAnEarlierJournalRead(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	start := c.now().UnixMicro()
	run := s.Begin(defaultPolicy())
	run.Record(transaction(c.step(time.Second), "first.example"))
	firstEnd := c.step(time.Second)
	run.Checkpoint(firstEnd, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, firstEnd).State)
	proof := s.VerifiedThrough()
	require.Equal(t, firstEnd, proof)

	run.Record(transaction(c.step(time.Second), "written-during-query.example"))
	end := c.step(time.Second)
	run.Checkpoint(end, dns.Stats{})
	result := s.CoverageAt(t.Context(), start, end, proof)
	assert.Equal(t, StatePartial, result.State)
	require.Len(t, result.Intervals, 2)
	assert.Equal(t, StateVerified, result.Intervals[0].State)
	assert.Equal(t, firstEnd, result.Intervals[0].BeforeUsec)
	assert.Equal(t, StateUnknown, result.Intervals[1].State)

	nextProof := s.VerifiedThrough()
	require.Equal(t, end, nextProof)
	assert.Equal(t, StateVerified, s.CoverageAt(t.Context(), start, end, nextProof).State)
}

func TestStorePreservesShortRunsWhileWorkerIsBlocked(t *testing.T) {
	for _, next := range []bool{false, true} {
		t.Run(fmt.Sprintf("successor-%t", next), func(t *testing.T) {
			testStoreShortRuns(t, next)
		})
	}
}

func testStoreShortRuns(t *testing.T, next bool) {
	t.Helper()
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 1)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	openReal := s.open
	var attempt atomic.Int64
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		if attempt.Add(1) == 1 {
			close(entered)
			<-unblock
		}
		return openReal(ctx, policy)
	}
	stop := startStore(t, s)
	first := s.Begin(defaultPolicy())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked open")
	}
	first.Record(transaction(c.step(time.Second), "queued.example"))
	c.step(time.Second)
	first.End()

	begin := c.step(time.Second)
	short := s.Begin(defaultPolicy())
	for i := range 3 {
		short.Record(transaction(c.step(time.Microsecond), fmt.Sprintf("rejected-%d.example", i)))
	}
	c.step(time.Second)
	short.End()

	c.step(time.Second)
	short = s.Begin(defaultPolicy())
	short.Record(transaction(c.step(time.Microsecond), "second-rejected.example"))
	lossAt := c.step(time.Microsecond)
	short.Checkpoint(lossAt, dns.Stats{PendingSkips: 2})
	end := c.step(time.Second)
	short.End()

	now := c.step(time.Second)
	var successor *Run
	if next {
		successor = s.Begin(defaultPolicy())
		defer successor.End()
	}
	close(unblock)

	check := func(store *Store) {
		t.Helper()
		result := store.Coverage(t.Context(), begin, end)
		require.Equal(t, StatePartial, result.State)
		require.Len(t, result.Intervals, 1)
		assert.Equal(t, Losses{QueueRejected: 4, PendingSkips: 2}, result.Intervals[0].Losses)
		assert.Equal(t, StateDisabled, store.Coverage(t.Context(), end, now).State)
	}
	check(s)
	if next {
		verifyCarryoverHorizon(t, s, successor, c, now, lossAt)
	}
	stop()

	c.step(time.Second)
	restarted := storeWithJournal(dir, c, 1)
	startStore(t, restarted)
	check(restarted)
}

func TestStoreObservedBoundsRecoverWhenSuspectFilesRotate(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	stop := startStore(t, s)
	policy := defaultPolicy()
	policy.MaxSize = 8 << 20
	policy.RotationSize = 128 << 10
	policy.RotationDuration = time.Second

	start := c.now().UnixMicro()
	run := s.Begin(policy)
	first := c.step(time.Second)
	run.Record(transaction(first, "early.example"))
	end := c.step(time.Microsecond)
	run.Checkpoint(end, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, end).State)

	run.Record(transaction(first-1, "overlap.example"))
	suspect := c.step(time.Microsecond)
	run.Checkpoint(suspect, dns.Stats{})
	uncertain := s.Coverage(t.Context(), first-1, suspect)
	require.NotNil(t, uncertain.Retained)
	assert.Equal(t, uint64(2), uncertain.Retained.Rows)
	assert.Zero(t, uncertain.Retained.FirstObservedUsec)
	run.End()
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	beforeRotation := restarted.Coverage(t.Context(), first-1, suspect)
	require.NotNil(t, beforeRotation.Retained)
	assert.Zero(t, beforeRotation.Retained.FirstObservedUsec)

	c.step(time.Second)
	run = restarted.Begin(policy)
	latest := c.step(time.Second)
	run.Record(transaction(latest, "rotated.example"))
	afterRotation := c.step(time.Microsecond)
	run.Checkpoint(afterRotation, dns.Stats{})
	current := restarted.Coverage(t.Context(), latest, afterRotation)
	require.NotNil(t, current.Retained)
	assert.Equal(t, StateVerified, current.State)
	assert.Equal(t, uint64(1), current.Retained.Rows)
	assert.Equal(t, latest, current.Retained.FirstObservedUsec)
	assert.Equal(t, latest, current.Retained.LastObservedUsec)
	assert.Equal(t, StateExpired, restarted.Coverage(t.Context(), first-1, first).State)
}

func TestStoreCaptureLossAffectsPendingTerminalHorizon(t *testing.T) {
	for _, stats := range []dns.Stats{{PendingSkips: 1}, {SocketDrops: 1}, {ReassemblyDiscards: 1}} {
		t.Run(fmt.Sprintf("stats-%d-%d-%d", stats.PendingSkips, stats.SocketDrops, stats.ReassemblyDiscards), func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			s := storeWithJournal(dir, c, 8)
			startStore(t, s)
			start := c.now().UnixMicro()
			run := s.Begin(defaultPolicy())
			checkpoint := c.step(time.Second)
			run.Checkpoint(checkpoint, stats)
			first := s.Coverage(t.Context(), start, checkpoint)
			require.Equal(t, StatePartial, first.State)
			require.Len(t, first.Intervals, 1)
			assert.Equal(t, Losses{PendingSkips: stats.PendingSkips, SocketDrops: stats.SocketDrops, ReassemblyDiscards: stats.ReassemblyDiscards}, first.Intervals[0].Losses)

			end := c.step(10 * time.Second)
			run.Checkpoint(end, stats)
			affected := s.Coverage(t.Context(), checkpoint, checkpoint+dns.QueryTimeoutUsec+1)
			require.Equal(t, StatePartial, affected.State)
			require.Len(t, affected.Intervals, 1)
			assert.Equal(t, Losses{}, affected.Intervals[0].Losses)
			assert.Equal(t, StateVerified, s.Coverage(t.Context(), checkpoint+dns.QueryTimeoutUsec+1, end).State)
		})
	}
}

func TestStoreCaptureLossHorizonSurvivesReplacementAndRestart(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart-%t", restart), func(t *testing.T) {
			dir := testDir(t)
			c := newClock()
			s := storeWithJournal(dir, c, 8)
			stop := startStore(t, s)
			begin := c.now().UnixMicro()
			first := s.Begin(defaultPolicy())
			lossAt := c.step(time.Second)
			first.Checkpoint(lossAt, dns.Stats{SocketDrops: 2})
			before := s.Coverage(t.Context(), begin, lossAt)
			require.Equal(t, StatePartial, before.State)
			require.Len(t, before.Intervals, 1)
			assert.Equal(t, Losses{SocketDrops: 2}, before.Intervals[0].Losses)

			c.step(time.Second)
			first.End()
			if restart {
				stop()
				c.step(time.Second)
				s = storeWithJournal(dir, c, 8)
				startStore(t, s)
			}
			replacedAt := c.now().UnixMicro()
			next := s.Begin(defaultPolicy())
			verifyCarryoverHorizon(t, s, next, c, replacedAt, lossAt)
		})
	}
}

func TestStoreCaptureLossHorizonUsesFinalRejectedCheckpoint(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 1)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	openReal := s.open
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		close(entered)
		<-unblock
		return openReal(ctx, policy)
	}
	startStore(t, s)
	begin := c.now().UnixMicro()
	first := s.Begin(defaultPolicy())
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked open")
	}
	at := c.step(time.Second)
	first.Record(transaction(at, "queued.example"))
	lossAt := c.step(time.Second)
	first.Checkpoint(lossAt, dns.Stats{ReassemblyDiscards: 3})
	retiredAt := c.step(time.Second)
	first.End()
	replacedAt := c.step(time.Second)
	next := s.Begin(defaultPolicy())
	close(unblock)
	before := s.Coverage(t.Context(), begin, retiredAt)
	require.Equal(t, StatePartial, before.State)
	require.Len(t, before.Intervals, 1)
	assert.Equal(t, Losses{ReassemblyDiscards: 3}, before.Intervals[0].Losses)
	verifyCarryoverHorizon(t, s, next, c, replacedAt, lossAt)
}

func verifyCarryoverHorizon(t *testing.T, s *Store, run *Run, c *clock, began, lossAt int64) {
	t.Helper()
	horizon := lossAt + dns.QueryTimeoutUsec + 1
	require.Less(t, began, horizon)
	end := c.step(10 * time.Second)
	run.Checkpoint(end, dns.Stats{})
	partial := s.Coverage(t.Context(), began, horizon)
	require.Equal(t, StatePartial, partial.State)
	require.Len(t, partial.Intervals, 1)
	assert.Equal(t, ReasonCaptureLossTail, partial.Intervals[0].Reason)
	assert.Equal(t, Losses{}, partial.Intervals[0].Losses)
	assert.Equal(t, StateVerified, s.Coverage(t.Context(), horizon, end).State)
}

func TestStoreClockRollbackWithUnclaimedRunDowngradesPriorCoverage(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 1)
	entered, unblock := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	}()
	openReal := s.open
	var attempt atomic.Int64
	s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		if attempt.Add(1) == 2 {
			close(entered)
			<-unblock
		}
		return openReal(ctx, policy)
	}
	stop := startStore(t, s)
	begin := c.now().UnixMicro()
	first := s.Begin(defaultPolicy())
	verifiedUntil := c.step(10 * time.Second)
	first.Checkpoint(verifiedUntil, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), begin, verifiedUntil).State)
	first.End()

	c.step(time.Second)
	policy := defaultPolicy()
	policy.RotationDuration += time.Second
	second := s.Begin(policy)
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("recorder never entered the blocked open")
	}
	second.Record(transaction(c.step(time.Second), "queued.example"))
	second.End()

	lossStart := c.step(-8 * time.Second)
	require.Greater(t, lossStart, begin)
	skipped := s.Begin(policy)
	skipped.Record(transaction(c.step(time.Second), "rejected-rollback.example"))
	lossEnd := c.step(time.Second)
	require.Less(t, lossEnd, verifiedUntil)
	skipped.End()
	c.step(20 * time.Second)
	close(unblock)

	check := func(store *Store) {
		t.Helper()
		result := store.Coverage(t.Context(), lossStart+50, lossEnd-50)
		require.Equal(t, StateUnknown, result.State)
		assert.Equal(t, ReasonClockOverlap, result.Reason)
		require.Len(t, result.OverlappingLosses, 1)
		assert.Equal(t, lossStart, result.OverlappingLosses[0].AfterUsec)
		assert.Equal(t, lossEnd, result.OverlappingLosses[0].BeforeUsec)
		assert.Equal(t, Losses{QueueRejected: 1}, result.OverlappingLosses[0].Losses)
		for _, interval := range result.Intervals {
			assert.Zero(t, interval.Losses.QueueRejected)
		}
		for _, window := range [][2]int64{{begin, lossStart}, {lossEnd, verifiedUntil}} {
			otherwise := store.Coverage(t.Context(), window[0], window[1])
			assert.Equal(t, StateVerified, otherwise.State)
			assert.Empty(t, otherwise.OverlappingLosses)
		}
	}
	check(s)
	stop()

	restarted := storeWithJournal(dir, c, 1)
	startStore(t, restarted)
	check(restarted)
}
