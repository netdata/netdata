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

func TestStoreReplacesOversizedPolicyFileAndResumesRecording(t *testing.T) {
	dir := testDir(t)
	require.NoError(t, os.MkdirAll(dir, 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, stateName), make([]byte, maxStateSize+1), 0o600))
	c := newClock()
	store := storeWithJournal(dir, c, 8)
	startStore(t, store)
	run := store.Begin(defaultPolicy())
	start := c.afterWarmup()
	observed := c.step(time.Second)
	run.Record(transaction(observed, "recovered.example"))
	finish := c.step(time.Second)
	run.checkpointAt(finish, dns.Stats{})
	result := store.Coverage(t.Context(), start, finish)
	require.Equal(t, StateVerified, result.State)
	require.NotNil(t, result.Retained)
	require.EqualValues(t, 1, result.Retained.Rows)
	require.Equal(t, StateUnknown, store.Coverage(t.Context(), start-2, start-1).State)
	_, err := readStoredPolicy(dir)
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
	require.NotEqual(t, StateVerified, failed.State)
	require.Nil(t, failed.Retained)

	recoveredAt := c.step(retryInterval + time.Second)
	run.Record(transaction(recoveredAt, "recovered.example"))
	finish := c.step(time.Second)
	run.checkpointAt(finish, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	recovered := s.Coverage(t.Context(), beforeRecovery, finish)
	require.Equal(t, StateUnknown, recovered.State)
	require.NotNil(t, recovered.Retained)
	assert.Equal(t, uint64(1), recovered.Retained.Rows)
	assert.Equal(t, recoveredAt, recovered.Retained.FirstObservedUsec)
	healthyStart := c.step(10 * time.Second)
	healthyEnd := c.step(time.Second)
	run.checkpointAt(healthyEnd, dns.Stats{SocketDrops: 3, PendingSkips: 2})
	assert.Equal(t, StateVerified, s.Coverage(t.Context(), healthyStart, healthyEnd).State)
}

// Return the real writer's non-admission error before accepting the next event.
type busyHistoryWriter struct {
	streamWriter
	full int
}

func (b *busyHistoryWriter) Write(e dns.Event) error {
	if b.full > 0 {
		b.full--
		return eventjournal.ErrQueueFull
	}
	return b.streamWriter.Write(e)
}

func TestWriterPressurePreservesSettlement(t *testing.T) {
	for _, tc := range []struct {
		name       string
		full       int
		failSync   bool
		wantSynced uint64
	}{
		{name: "transient", full: 1},
		{name: "persistent", full: 2, wantSynced: 1},
		{name: "failed sync", full: 2, failSync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newClock()
			s := storeWithJournal(testDir(t), c, 8)
			w := worker{store: s}
			require.True(t, w.prepare(stateFor(s.Begin(defaultPolicy()))))
			require.NotNil(t, w.writer)
			defer w.lease.UnlockAll()
			defer w.closeWriter()
			at := c.afterWarmup()
			if tc.failSync {
				w.writer = &failInventoryAfterWrite{streamWriter: w.writer}
			}
			require.True(t, w.write(transaction(at, "before.example")))
			busy := &busyHistoryWriter{streamWriter: w.writer, full: tc.full}
			w.writer = busy
			reply := w.applyRecord(&ownerRequest{kind: recordEvents, events: []dns.Event{transaction(at+1, "next.example")}})
			require.NoError(t, reply.err)
			require.Equal(t, tc.wantSynced, reply.receipt.Synced)
			if tc.failSync {
				// The first event may be durable. The second never entered the writer.
				require.Equal(t, uint64(1), reply.receipt.Uncertain)
				require.Equal(t, uint64(1), reply.receipt.Rejected)
				require.Zero(t, reply.receipt.Ready)
				require.Empty(t, s.Proof())
				return
			}
			require.Zero(t, reply.receipt.Rejected+reply.receipt.Uncertain)
			finish := w.applyRecord(&ownerRequest{kind: recordFinish})
			require.NoError(t, finish.err)
			require.Equal(t, uint64(2), finish.receipt.Synced)
			require.Equal(t, uint64(2), w.retained.Rows)
			require.Empty(t, s.Proof())
		})
	}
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
		_, _ = f.streamWriter.RetentionInventory()
		return eventjournal.RetentionInventory{}, errors.New("test durability unconfirmed")
	}
	return f.streamWriter.RetentionInventory()
}

type failHistoryClose struct{ streamWriter }

func (f failHistoryClose) Close() error {
	return errors.Join(f.streamWriter.Close(), errors.New("test close failed"))
}

func TestHistoryOwnerFinalBarrier(t *testing.T) {
	for name, tc := range map[string]struct {
		inventoryFails bool
		closeFails     bool
	}{
		"success":          {},
		"failed inventory": {inventoryFails: true},
		"failed close":     {closeFails: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := newClock()
			s := storeWithJournal(testDir(t), c, 0)
			open := s.open
			s.open = func(ctx context.Context, policy eventjournal.Policy) (streamWriter, error) {
				writer, err := open(ctx, policy)
				if err != nil {
					return nil, err
				}
				if tc.inventoryFails {
					return &failInventoryAfterWrite{streamWriter: writer}, nil
				}
				if tc.closeFails {
					return failHistoryClose{writer}, nil
				}
				return writer, nil
			}
			s.incoming = make(chan *ownerRequest)
			go s.work()
			send := func(req ownerRequest) ownerReply {
				req.reply = make(chan ownerReply, 1)
				s.incoming <- &req
				return <-req.reply
			}
			at := c.afterWarmup()
			state := recordingState{Generation: 1, Start: at, Safe: at, Policy: defaultPolicy()}
			prepared := send(ownerRequest{kind: recordPrepare, state: state})
			require.NoError(t, prepared.err)
			require.EqualValues(t, 1, prepared.receipt.Ready)
			batch := send(ownerRequest{kind: recordEvents, events: []dns.Event{transaction(at, "pending.example")}})
			require.NoError(t, batch.err)
			require.Zero(t, batch.receipt.settled())
			finish := send(ownerRequest{kind: recordFinish})
			close(s.stop)
			err := errors.Join(finish.err, s.Finalize(t.Context()))
			switch {
			case tc.inventoryFails:
				require.ErrorContains(t, err, "test durability unconfirmed")
			case tc.closeFails:
				require.ErrorContains(t, err, "test close failed")
			default:
				require.NoError(t, err)
				require.Equal(t, uint64(1), finish.receipt.Synced)
			}
		})
	}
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

	run := s.Begin(defaultPolicy())
	start := c.afterWarmup()
	first := c.step(time.Second)
	run.checkpointAt(first, dns.Stats{})
	healthy := s.Coverage(t.Context(), start, first)
	require.Equal(t, StateVerified, healthy.State)
	require.NotNil(t, healthy.Retained)
	require.Zero(t, healthy.Retained.Rows)
	observed := c.step(time.Second)
	run.Record(transaction(observed, "in-doubt.example"))
	firstEnd := c.step(time.Second)
	run.checkpointAt(firstEnd, dns.Stats{})
	uncertain := s.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateUnknown, uncertain.State)
	require.Nil(t, uncertain.Retained)

	newEvent := c.step(retryInterval + time.Second)
	run.Record(transaction(newEvent, "healthy.example"))
	finish := c.step(time.Second)
	run.checkpointAt(finish, dns.Stats{})
	recovered := s.Coverage(t.Context(), firstEnd, finish)
	require.Equal(t, StateUnknown, recovered.State)
	require.NotNil(t, recovered.Retained)
	assert.Equal(t, uint64(2), recovered.Retained.Rows)
	stop()

	restarted := storeWithJournal(dir, c, 8)
	startStore(t, restarted)
	uncertain = restarted.Coverage(t.Context(), start, firstEnd)
	require.Equal(t, StateUnknown, uncertain.State)
	require.NotNil(t, uncertain.Retained)
	assert.EqualValues(t, 2, uncertain.Retained.Rows)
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
	healthy := c.step(10 * time.Second)
	nextEnd := c.step(time.Second)
	run.checkpointAt(nextEnd, dns.Stats{})
	quiet := s.Coverage(t.Context(), healthy, nextEnd)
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
		confirmed := c.afterWarmup()
		run.Record(transaction(c.step(time.Second), "verified.example"))
		checkpoint := c.step(time.Second)
		run.checkpointAt(checkpoint, dns.Stats{})
		require.Equal(t, StateVerified, s.Coverage(t.Context(), confirmed, checkpoint).State)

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

	before := c.afterWarmup() + (4 * time.Second).Microseconds()
	c.usec.Store(before)
	s := storeWithJournal(dir, c, 8)
	startStore(t, s)
	checkpoint := start + dns.QueryTimeoutUsec + 1 + (2 * time.Second).Microseconds()
	previous := s.Coverage(t.Context(), checkpoint-1, checkpoint)
	require.Equal(t, StateUnknown, previous.State)
	require.NotNil(t, previous.Retained)
	assert.Equal(t, uint64(2), previous.Retained.Rows)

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
