// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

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
	run.checkpointAt(finish, dns.Stats{})
	result := store.Coverage(t.Context(), start, finish)
	require.Equal(t, StateVerified, result.State)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 1, result.Retained.Rows)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), start-2, start-1).State)
	_, err := readLedger(dir)
	require.NoError(t, err)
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
	run.checkpointAt(beforeRecovery, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	failed := s.Coverage(t.Context(), start, beforeRecovery)
	require.Equal(t, StatePartial, failed.State)
	require.Len(t, failed.Intervals, 1)
	assert.Equal(t, Losses{SocketDrops: 3, PendingSkips: 2, QueueRejected: 10, RecorderRejected: 2}, failed.Intervals[0].Losses)

	recoveredAt := c.step(retryInterval + time.Second)
	run.Record(transaction(recoveredAt, "recovered.example"))
	finish := c.step(time.Second)
	run.checkpointAt(finish, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	recovered := s.Coverage(t.Context(), beforeRecovery, finish)
	require.Equal(t, StateUnknown, recovered.State)
	assert.Equal(t, ReasonStorage, recovered.Reason)
	require.NotNil(t, recovered.Retained)
	assert.Equal(t, uint64(1), recovered.Retained.Rows)
	assert.Equal(t, recoveredAt, recovered.Retained.FirstObservedUsec)
	healthyEnd := c.step(time.Second)
	run.checkpointAt(healthyEnd, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	assert.Equal(t, StateVerified, s.Coverage(t.Context(), finish, healthyEnd).State)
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
	run.checkpointAt(firstEnd, dns.Stats{})
	uncertain := s.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateUnknown, uncertain.State)
	require.Equal(t, ReasonUncertainWrites, uncertain.Reason)
	require.Len(t, uncertain.Intervals, 1)
	assert.Equal(t, uint64(1), uncertain.Intervals[0].Losses.UncertainWrites)

	newEvent := c.step(retryInterval + time.Second)
	run.Record(transaction(newEvent, "healthy.example"))
	finish := c.step(time.Second)
	run.checkpointAt(finish, dns.Stats{})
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
	run.checkpointAt(end, dns.Stats{})
	interrupted := s.Coverage(t.Context(), start, end)
	assert.Equal(t, StateUnknown, interrupted.State)
	assert.Equal(t, ReasonStorage, interrupted.Reason)
	nextEnd := c.step(time.Second)
	run.checkpointAt(nextEnd, dns.Stats{})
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
		run.checkpointAt(checkpoint, dns.Stats{})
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
	run.checkpointAt(end, dns.Stats{})
	current := s.Coverage(t.Context(), latest, end)
	require.NotNil(t, current.Retained)
	assert.Equal(t, uint64(1), current.Retained.Rows)
	assert.Equal(t, latest, current.Retained.FirstObservedUsec)
}
