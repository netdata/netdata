// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStore_ReleasedHistory(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		root := t.TempDir()
		store := newTestStore(t, root)
		rec := newTestRecorder(t, store, "removed", DefaultPolicy())
		at := time.Now()
		require.NoError(t, rec.AddSample(ctx, Sample{
			ID:         "kept",
			Time:       at,
			ServerTime: at,
			Source:     SourceAgent,
			Interval:   10 * time.Second,
		}, nil))
		require.NoError(t, rec.Release(ctx)) // a pending marker must survive even without an explicit flush
		assertClosed := func() {
			t.Helper()
			synctest.Wait()
			active, err := filepath.Glob(filepath.Join(rec.Dir(), "*", journalName+".journal"))
			require.NoError(t, err)
			assert.Empty(t, active, "a job without a recorder must not retain an active journal")
		}
		assertClosed()
		require.NoError(t, store.Finalize(ctx))
		restarted := newTestStore(t, root)
		require.NoError(t, restarted.Maintain(ctx))
		assertClosed()
		streams, err := restarted.Streams()
		require.NoError(t, err)
		require.Len(t, streams, 1)
		require.NoError(t, streams[0].Flush(ctx))
		inventory, err := streams[0].Inventory(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 1, inventory.Summary().Rows)
		last, err := streams[0].LastSample(ctx)
		require.NoError(t, err)
		require.NotNil(t, last)
		assert.Equal(t, "kept", last.ID)
		assertClosed()
	})
}

func TestStore_RecorderOwnership(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t, t.TempDir())
	first := newTestRecorder(t, store, "local", DefaultPolicy())
	_, err := store.Record(ctx, "local", DefaultPolicy())
	assert.ErrorIs(t, err, eventjournal.ErrStreamBusy)
	require.NoError(t, first.Release(ctx))

	next := newTestRecorder(t, store, "local", DefaultPolicy())
	defer next.Release(ctx)
	require.NoError(t, first.Release(ctx))
	_, err = first.Open(ctx)
	assert.ErrorIs(t, err, eventjournal.ErrClosed)
	sample := Sample{
		ID:     "late",
		Source: SourceAgent,
		Time:   time.Now(),
	}
	assert.ErrorIs(t, first.AddSample(ctx, sample, nil), eventjournal.ErrClosed)
	assert.ErrorIs(t, first.Flush(ctx), eventjournal.ErrClosed)
	require.NoError(t, store.Maintain(ctx))
	require.NoError(t, next.Flush(ctx))
	assert.Empty(t, collect(t, next.Samples(ctx, time.Time{})))
}

func TestStore_ReducedSizeLimit(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := newTestStore(t, root)
	policy := DefaultPolicy()
	// Use a few small archives to exercise the same size policy as larger streams.
	policy.RotationDuration = time.Second
	const samples = 10
	const reducedSize = 24 << 20
	seed := func(job string) *Recorder {
		t.Helper()
		r := newTestRecorder(t, store, job, policy)
		defer r.Release(ctx)
		now := time.Now()
		for i := samples; i > 0; i-- {
			at := now.Add(-time.Duration(i) * 2 * time.Second)
			sample := Sample{
				ID:         strconv.Itoa(i),
				Time:       at,
				ServerTime: at,
				Source:     SourceAgent,
			}
			require.NoError(t, r.AddSample(ctx, sample, nil))
		}
		inventory, err := r.Inventory(ctx)
		require.NoError(t, err)
		require.EqualValues(t, samples, inventory.Summary().Rows)
		require.Greater(t, inventory.Bytes, uint64(reducedSize))
		return r
	}
	seed("local")
	retired := seed("retired")
	policy.MaxSize = reducedSize
	checkLimit := func(stream *Stream) {
		t.Helper()
		inventory, err := stream.Inventory(ctx)
		require.NoError(t, err)
		require.LessOrEqual(t, inventory.Bytes, policy.MaxSize)
		last, err := stream.LastSample(ctx)
		require.NoError(t, err)
		require.NotNil(t, last)
		assert.Equal(t, "1", last.ID)
		var size uint64
		require.NoError(t, filepath.WalkDir(stream.Dir(), func(_ string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			info, err := entry.Info()
			if err == nil {
				size += uint64(info.Size())
			}
			return err
		}))
		assert.LessOrEqual(t, size, policy.MaxSize+policy.MaxSize/20)
	}
	r := newTestRecorder(t, store, "local", policy)
	checkLimit(&r.Stream)
	require.NoError(t, r.Release(ctx))
	require.NoError(t, store.Finalize(ctx))

	// Model a shutdown between saving the smaller policy and opening the
	// writer. A retired job has no recorder to enforce that policy on restart.
	data, err := json.Marshal(map[string]any{"version": 1, "job": retired.Job, "policy": policy})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(retired.Dir(), "policy.json"), data, 0o640))
	restarted := newTestStore(t, root)
	require.NoError(t, restarted.Maintain(ctx))
	streams, err := restarted.Streams()
	require.NoError(t, err)
	require.Len(t, streams, 2)
	for _, stream := range streams {
		checkLimit(stream)
	}
}

func TestStore_FailedHandoff(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t, t.TempDir())
	first := newTestRecorder(t, store, "local", DefaultPolicy())
	require.NoError(t, first.add(ctx, &row{}), "failure happens after queuing")
	require.ErrorContains(t, first.Release(ctx), "empty session history row")
	_, err := first.Inventory(ctx)
	require.ErrorIs(t, err, eventjournal.ErrJournalReplaced)

	next := newTestRecorder(t, store, "local", DefaultPolicy())
	defer next.Release(ctx)
	require.NoError(t, next.AddSample(ctx, Sample{
		ID:     "first",
		Time:   time.Now(),
		Source: SourceAgent,
	}, nil))
	inventory, err := next.Inventory(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 1, inventory.Summary().Rows)
}

func TestStream_InventoryDoesNotCreate(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := newTestStore(t, root)
	r := newTestRecorder(t, store, "local", DefaultPolicy())
	terminal := NewStore(root, testHost(t))
	streams, err := terminal.Streams()
	require.NoError(t, err)
	require.Len(t, streams, 1)
	assert.True(t, streams[0].ReadOnly())
	_, err = streams[0].Inventory(ctx)
	assert.ErrorIs(t, err, eventjournal.ErrNotStarted)

	require.NoError(t, r.Release(ctx))
	require.NoError(t, store.Maintain(ctx))
	require.NoDirExists(t, r.Dir())
	_, err = r.Inventory(ctx)
	assert.ErrorIs(t, err, eventjournal.ErrJournalReplaced)
	assert.NoDirExists(t, r.Dir())
}

// AddSample and its explicit flush exercise a typical sample of 200 sessions.
// Encoding and queueing are linear in the sample size, with one reservation per
// operation. Timing reflects the local disk and is not a CI threshold.
func BenchmarkRecorderSample(b *testing.B) {
	hostDir := b.TempDir()
	host := eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: hostDir,
		}
	})
	store := NewStore(b.TempDir(), host)
	runTestStore(b, store)
	ctx := b.Context()
	recorder, err := store.Record(ctx, "local", DefaultPolicy())
	require.NoError(b, err)
	defer recorder.Release(ctx)
	sessions := make([]Session, 200)
	for i := range sessions {
		sessions[i] = Session{
			ID:   51 + i,
			Role: RoleRootBlocker,
			Head: HeadSession,
		}
	}
	sample := Sample{
		ID:       "sample",
		Source:   SourceAgent,
		Interval: 10 * time.Second,
	}
	b.ReportAllocs()
	for b.Loop() {
		sample.Time = time.Now()
		if err := recorder.AddSample(ctx, sample, sessions); err != nil {
			b.Fatal(err)
		}
		if err := recorder.Flush(ctx); err != nil {
			b.Fatal(err)
		}
	}
}
