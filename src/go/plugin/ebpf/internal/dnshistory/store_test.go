// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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

func (testHost) BootID() sdkjournal.UUID { return sdkjournal.UUID{2} }

func (testHost) MonotonicUsec() uint64 { return 1 }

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

func (c *clock) afterWarmup() int64 {
	return c.step(time.Duration(dns.QueryTimeoutUsec+1) * time.Microsecond)
}

// Begin admits a synthetic capture generation without a packet reader.
func (s *Store) Begin(policy eventjournal.Policy) *Run {
	return s.begin(&Run{store: s, policy: policy})
}

func (r *Run) checkpointAt(at int64, stats dns.Stats) {
	r.Checkpoint(dns.HistoryCheckpoint{AtUsec: at, VerifiedThroughUsec: at, Stats: stats})
}

func storeWithJournal(dir string, c *clock, capacity int) *Store {
	store := newStore(dir, c.now, capacity)
	store.open = openTestJournal(dir)
	return store
}

func openTestJournal(dir string) func(context.Context, eventjournal.Policy) (streamWriter, error) {
	return func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
		return openHistoryWriter(ctx, dir, policy, testHost{}, 32)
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

func TestStoreOffDoesNotCreateHistory(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 4)
	startStore(t, s)
	start := c.now().UnixMicro()
	now := c.step(time.Minute)
	result := s.Coverage(t.Context(), start, now)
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

	run := s.Begin(defaultPolicy())
	start := c.afterWarmup()
	observed := c.step(time.Second)
	run.Record(transaction(observed, "reply.example"))
	expired := transaction(observed, "unanswered.example")
	expired.TimedOut = true
	run.Record(expired)
	firstEnd := c.step(time.Second)
	run.checkpointAt(firstEnd, dns.Stats{})

	full := s.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateVerified, full.State)
	require.NotNil(t, full.Retained)
	assert.Equal(t, uint64(2), full.Retained.Rows)
	assert.Equal(t, observed, full.Retained.FirstObservedUsec)
	assert.Equal(t, observed, full.Retained.LastObservedUsec)
	assert.Equal(t, observed+1, full.Retained.LastJournalUsec)

	quietEnd := c.step(time.Second)
	run.checkpointAt(quietEnd, dns.Stats{})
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
	require.Equal(t, StateUnknown, retained.State)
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
		// On Windows, Go synthesizes permission bits from the read-only attribute.
		if runtime.GOOS != "windows" {
			assert.Zero(t, info.Mode().Perm()&0o037)
		}
		if f.Entries > 0 {
			checkRows(t, f.Path)
		}
	}
	info, err := os.Stat(filepath.Join(dir, stateName))
	require.NoError(t, err)
	if runtime.GOOS != "windows" {
		assert.Equal(t, fs.FileMode(0o600), info.Mode().Perm())
	}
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

func TestStoreCheckpointCannotVerifyAnEarlierJournalRead(t *testing.T) {
	dir := testDir(t)
	c := newClock()
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	run := s.Begin(defaultPolicy())
	start := c.afterWarmup()
	run.Record(transaction(c.step(time.Second), "first.example"))
	firstEnd := c.step(time.Second)
	run.checkpointAt(firstEnd, dns.Stats{})
	require.Equal(t, StateVerified, s.Coverage(t.Context(), start, firstEnd).State)
	proof := s.Proof()

	run.Record(transaction(c.step(time.Second), "written-during-query.example"))
	end := c.step(time.Second)
	run.checkpointAt(end, dns.Stats{})
	result := s.CoverageAt(t.Context(), start, end, proof)
	assert.Equal(t, StateUnknown, result.State)
	assert.Equal(t, StateVerified, s.CoverageAt(t.Context(), start, firstEnd, proof).State)
	assert.Equal(t, StateVerified, s.Coverage(t.Context(), start, end).State)
}
