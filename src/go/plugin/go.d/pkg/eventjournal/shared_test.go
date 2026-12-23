// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newTestSharedWriter counts stream opens in opens when it is not nil.
func newTestSharedWriter(
	dir string,
	policy Policy,
	onFailure func(error),
	opens *atomic.Int64,
) *SharedWriter[*testEvent] {
	report := func(err error, _ EntryCounts) {
		if onFailure != nil {
			onFailure(err)
		}
	}
	return NewSharedWriter(SharedWriterConfig[*testEvent]{
		Writer: WriterConfig[*testEvent]{
			Dir:           dir,
			Source:        testSource,
			Policy:        policy,
			Encoder:       testEncoder{},
			QueueCapacity: 16,
			OnFailure:     report,
		},
		Host: func() (Host, error) {
			if opens != nil {
				opens.Add(1)
			}
			return newTestHost(), nil
		},
	})
}

func streamEntries(t *testing.T, dir string) uint64 {
	t.Helper()
	inventory, err := sdkjournal.InspectRootRetention(dir, testSource)
	require.NoError(t, err)
	var entries uint64
	for _, file := range inventory.Files {
		entries += file.Entries
	}
	return entries
}

// writeAccepted retries a full queue so a test producer counts only entries the stream accepted.
func writeAccepted(ctx context.Context, sw *SharedWriter[*testEvent], entry *testEvent) error {
	for {
		err := sw.Write(ctx, entry)
		if !errors.Is(err, ErrQueueFull) {
			return err
		}
		time.Sleep(time.Millisecond)
	}
}

func TestNewSharedWriterRejectsAmbiguousHost(t *testing.T) {
	tests := map[string]struct {
		cfg     SharedWriterConfig[*testEvent]
		wantMsg string
	}{
		"missing host source": {
			cfg:     SharedWriterConfig[*testEvent]{},
			wantMsg: "eventjournal: nil shared writer host source",
		},
		"host set on the writer config": {
			cfg: SharedWriterConfig[*testEvent]{
				Writer: WriterConfig[*testEvent]{
					Host: newTestHost(),
				},
				Host: func() (Host, error) { return newTestHost(), nil },
			},
			wantMsg: "eventjournal: shared writer gets its host from SharedWriterConfig.Host",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.PanicsWithValue(t, test.wantMsg, func() { NewSharedWriter(test.cfg) })
		})
	}
}

func TestSharedWriterOpensOnFirstWriteAndClosesOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "postgres", "plans")
	sw := newTestSharedWriter(dir, testPolicy, nil, nil)
	assert.NoDirExists(t, dir, "nothing is opened before the first write")

	require.NoError(t, sw.Write(t.Context(), newTestEvent("first")))
	require.NoError(t, sw.Write(t.Context(), newTestEvent("second")))
	require.NoError(t, sw.Close())
	assert.EqualValues(t, 2, streamEntries(t, dir))

	assert.ErrorIs(t, sw.Write(t.Context(), newTestEvent("late")), ErrClosed)
	assert.ErrorIs(t, sw.OpenExisting(t.Context()), ErrClosed)
	assert.NoError(t, sw.Close())
}

// Jobs start, write and stop in overlapping waves while the stream stays open; every accepted entry is stored.
func TestSharedWriterConcurrentProducers(t *testing.T) {
	dir := t.TempDir()
	var opens atomic.Int64
	sw := newTestSharedWriter(dir, testPolicy, nil, &opens)

	const waves, jobsPerWave, entriesPerJob = 5, 4, 25
	var accepted atomic.Int64
	var jobs sync.WaitGroup
	for wave := range waves {
		for job := range jobsPerWave {
			jobs.Go(func() {
				for i := range entriesPerJob {
					entry := newTestEvent(fmt.Sprintf("wave %d job %d entry %d", wave, job, i))
					if !assert.NoError(t, writeAccepted(t.Context(), sw, entry)) {
						return
					}
					accepted.Add(1)
				}
			})
		}
		jobs.Go(func() { assert.NoError(t, sw.OpenExisting(t.Context())) })
		time.Sleep(time.Millisecond) // the next wave starts while this one still writes
	}
	jobs.Wait()

	require.NoError(t, sw.Close())
	assert.EqualValues(t, waves*jobsPerWave*entriesPerJob, accepted.Load())
	assert.EqualValues(t, accepted.Load(), streamEntries(t, dir))
	assert.EqualValues(t, 1, opens.Load(), "producer starts and stops never reopen the stream")
}

// The first worker failure stops the stream; the next Write replaces it and history continues. A failure whose error
// wraps ErrQueueFull is still a failure, not a full queue.
func TestSharedWriterReopensAfterFailure(t *testing.T) {
	tests := map[string]struct {
		encodeErr error
	}{
		"encoder error": {
			encodeErr: errors.New("bad entry"),
		},
		"encoder error wrapping ErrQueueFull": {
			encodeErr: fmt.Errorf("bad entry: %w", ErrQueueFull),
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			failures := make(chan error, 4)
			var opens atomic.Int64
			sw := newTestSharedWriter(dir, testPolicy, func(err error) { failures <- err }, &opens)

			require.NoError(t, sw.Write(t.Context(), newTestEvent("before")))
			bad := newTestEvent("bad")
			bad.err = test.encodeErr
			require.NoError(t, sw.Write(t.Context(), bad))
			select {
			case err := <-failures:
				assert.Equal(t, test.encodeErr, err)
			case <-time.After(5 * time.Second):
				t.Fatal("the worker failure was not reported")
			}

			require.NoError(t, sw.Write(t.Context(), newTestEvent("after")))
			require.NoError(t, sw.Close())
			assert.EqualValues(t, 2, streamEntries(t, dir))
			assert.Empty(t, failures, "each failure is reported once")
			assert.EqualValues(t, 2, opens.Load(), "the failed stream was replaced once")
		})
	}
}

// A failed open is returned to the producer. The writer tries again after a wait, so that a cause such as a full disk
// does not cause an open for each entry.
func TestSharedWriterOpenFailureRecovers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "stream")
	require.NoError(t, os.Mkdir(dir, 0o700))
	var hostErr error
	var opens int
	now := time.Now()
	sw := NewSharedWriter(SharedWriterConfig[*testEvent]{
		Writer: WriterConfig[*testEvent]{
			Dir:     dir,
			Source:  testSource,
			Policy:  testPolicy,
			Encoder: testEncoder{},
		},
		Host: func() (Host, error) {
			opens++
			return newTestHost(), hostErr
		},
	})
	sw.now = func() time.Time { return now }
	defer func() { assert.NoError(t, sw.Close()) }()

	errHost := errors.New("host identity unavailable")
	hostErr = errHost
	assert.ErrorIs(t, sw.Write(t.Context(), newTestEvent("no host")), errHost)
	hostErr = nil
	now = now.Add(reopenInterval - time.Nanosecond)
	assert.ErrorIs(t, sw.Write(t.Context(), newTestEvent("waiting")), errHost)
	assert.ErrorIs(t, sw.Open(t.Context()), errHost)
	assert.ErrorIs(t, sw.OpenExisting(t.Context()), errHost)
	assert.Equal(t, 1, opens)

	require.NoError(t, os.Remove(dir))
	require.NoError(t, os.WriteFile(dir, nil, 0o600)) // Not a directory.
	now = now.Add(time.Nanosecond)
	errOpen := sw.Write(t.Context(), newTestEvent("no directory"))
	require.Error(t, errOpen)
	require.NoError(t, os.Remove(dir))
	assert.Equal(t, errOpen, sw.Write(t.Context(), newTestEvent("waiting")))

	now = now.Add(reopenInterval)
	require.NoError(t, sw.Write(t.Context(), newTestEvent("recovered")))
	assert.Equal(t, 3, opens)
	require.NoError(t, sw.Close())
	assert.EqualValues(t, 1, streamEntries(t, dir))
}

// After a restart, the old process can still hold the stream for a moment. That must not cost 10 seconds of events.
func TestSharedWriterTakesOverBusyStream(t *testing.T) {
	dir := t.TempDir()
	first := newTestSharedWriter(dir, testPolicy, nil, nil)
	require.NoError(t, first.Write(t.Context(), newTestEvent("first")))

	second := newTestSharedWriter(dir, testPolicy, nil, nil)
	require.ErrorIs(t, second.Write(t.Context(), newTestEvent("lost")), ErrStreamBusy)
	require.NoError(t, first.Close())
	require.NoError(t, second.Write(t.Context(), newTestEvent("second")))
	require.NoError(t, second.Close())
}

// Each open starts a new file. A disk that fails again right after a reopen must not cause one file for each entry.
func TestSharedWriterWaitsAfterRepeatedFailure(t *testing.T) {
	failed := make(chan error, 1)
	var opens atomic.Int64
	sw := newTestSharedWriter(t.TempDir(), testPolicy, func(err error) { failed <- err }, &opens)
	now := time.Now()
	sw.now = func() time.Time { return now }
	errDisk := errors.New("disk failed")
	fail := func() {
		t.Helper()
		bad := newTestEvent("bad")
		bad.err = errDisk
		require.NoError(t, sw.Write(t.Context(), bad))
		require.ErrorIs(t, <-failed, errDisk)
	}

	fail()
	require.NoError(t, sw.Write(t.Context(), newTestEvent("the first failure does not wait")))
	require.EqualValues(t, 2, opens.Load())
	fail()
	for range 3 {
		assert.ErrorIs(t, sw.Write(t.Context(), newTestEvent("waiting")), errDisk)
	}
	assert.EqualValues(t, 2, opens.Load())

	now = now.Add(reopenInterval)
	require.NoError(t, sw.Write(t.Context(), newTestEvent("recovered")))
	now = now.Add(reopenInterval)
	fail()
	require.NoError(t, sw.Write(t.Context(), newTestEvent("a failure after a while does not wait")))
	assert.EqualValues(t, 4, opens.Load())
	require.NoError(t, sw.Close())
}

// A producer that stops waiting does not make the others wait.
func TestSharedWriterIgnoresCanceledOpen(t *testing.T) {
	sw := newTestSharedWriter(t.TempDir(), testPolicy, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, sw.Write(ctx, newTestEvent("canceled")), context.Canceled)
	require.NoError(t, sw.Write(t.Context(), newTestEvent("other producer")))
	require.NoError(t, sw.Close())
}

func TestSharedWriterOpenCreatesStream(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "traps", "local")
	var opens atomic.Int64
	sw := newTestSharedWriter(dir, testPolicy, nil, &opens)
	require.NoError(t, sw.Open(t.Context()))
	assert.DirExists(t, dir)
	require.NoError(t, sw.Open(t.Context()))
	require.NoError(t, sw.Write(t.Context(), newTestEvent("event")))
	assert.EqualValues(t, 1, opens.Load())
	require.NoError(t, sw.Close())
	assert.ErrorIs(t, sw.Open(t.Context()), ErrClosed)
}

func TestSharedWriterCountsBinaryFieldsOverAllWriters(t *testing.T) {
	failed := make(chan error, 1)
	sw := newTestSharedWriter(t.TempDir(), testPolicy, func(err error) { failed <- err }, nil)
	assert.Zero(t, sw.BinaryEncodedFields())
	binary := newTestEvent("binary")
	binary.kind = "two\nlines"
	require.NoError(t, sw.Write(t.Context(), binary))
	bad := newTestEvent("bad")
	bad.err = errors.New("bad entry")
	require.NoError(t, sw.Write(t.Context(), bad))
	<-failed
	require.EqualValues(t, 1, sw.BinaryEncodedFields())

	require.NoError(t, sw.Write(t.Context(), binary), "this replaces the writer")
	assert.GreaterOrEqual(t, sw.BinaryEncodedFields(), uint64(1), "the counter never goes back")
	require.NoError(t, sw.Close())
	assert.EqualValues(t, 2, sw.BinaryEncodedFields())
}

// Close racing producers: each Write returns nil or ErrClosed, and every accepted entry is stored.
func TestSharedWriterCloseRacesWrites(t *testing.T) {
	for round := range 20 {
		dir := t.TempDir()
		sw := newTestSharedWriter(dir, testPolicy, nil, nil)
		var accepted atomic.Int64
		var producers sync.WaitGroup
		for range 4 {
			producers.Go(func() {
				for {
					err := writeAccepted(context.Background(), sw, newTestEvent("entry"))
					if errors.Is(err, ErrClosed) {
						return
					}
					if !assert.NoError(t, err) {
						return
					}
					accepted.Add(1)
				}
			})
		}
		time.Sleep(time.Duration(round%3) * time.Millisecond)
		require.NoError(t, sw.Close())
		producers.Wait()
		if accepted.Load() > 0 {
			assert.EqualValues(t, accepted.Load(), streamEntries(t, dir), "round %d", round)
		}
	}
}

func TestSharedWriterOpenExistingSkipsMissingStream(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "postgres", "plans")
	var hostLoads atomic.Int64
	sw := NewSharedWriter(SharedWriterConfig[*testEvent]{
		Writer: WriterConfig[*testEvent]{
			Dir:     dir,
			Source:  testSource,
			Policy:  testPolicy,
			Encoder: testEncoder{},
		},
		Host: func() (Host, error) {
			hostLoads.Add(1)
			return newTestHost(), nil
		},
	})

	require.NoError(t, sw.OpenExisting(t.Context()))
	assert.NoDirExists(t, dir)
	assert.Zero(t, hostLoads.Load(), "a missing stream loads no host identity")
	require.NoError(t, sw.Close())
}

// After a restart, OpenExisting deletes already expired files at open and keeps the stream open, so files that expire
// later are deleted by the idle retention sweep, all without a new entry.
func TestSharedWriterOpenExistingEnforcesRetention(t *testing.T) {
	dir := t.TempDir()
	seedArchivedFile := func(realtime time.Time) {
		seed, err := OpenWriter(t.Context(), WriterConfig[*testEvent]{
			Dir:     dir,
			Source:  testSource,
			Policy:  testPolicy,
			Host:    newTestHost(),
			Encoder: testEncoder{},
		})
		require.NoError(t, err)
		require.NoError(t, seed.Start())
		entry := newTestEvent("seed")
		entry.realtime = realtime.UnixMicro()
		require.NoError(t, seed.Write(entry))
		require.NoError(t, seed.Close())
	}
	seedArchivedFile(time.Now().Add(-48 * time.Hour))
	seedArchivedFile(time.Now())
	require.EqualValues(t, 2, streamEntries(t, dir))

	sw := newTestSharedWriter(dir, Policy{
		MaxDuration:  2 * time.Second,
		RotationSize: testPolicy.RotationSize,
	}, nil, nil)
	defer func() { assert.NoError(t, sw.Close()) }()
	require.NoError(t, sw.OpenExisting(t.Context()))
	require.NoError(t, sw.OpenExisting(t.Context()), "a second call keeps the open stream")
	assert.EqualValues(t, 1, streamEntries(t, dir), "the expired file is deleted at open")

	// Listing names is safe while the sweep deletes a file, unlike an inventory, which opens every file.
	archived := func() int {
		files, err := filepath.Glob(filepath.Join(dir, "*", testSource+"@*"))
		require.NoError(t, err)
		return len(files)
	}
	assert.Equal(t, 1, archived())
	assert.Eventually(t, func() bool { return archived() == 0 }, 6*time.Second, 50*time.Millisecond,
		"the idle sweep deletes the file that expired after the open")
}
