// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStore_RecorderOwnership(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t, t.TempDir())
	first := newTestRecorder(t, store, "local", DefaultPolicy())
	_, err := store.Record(ctx, "local", DefaultPolicy())
	assert.ErrorIs(t, err, eventjournal.ErrStreamBusy)
	first.Release()

	next := newTestRecorder(t, store, "local", DefaultPolicy())
	defer next.Release()
	first.Release()
	_, err = first.Open(ctx)
	assert.ErrorIs(t, err, eventjournal.ErrClosed)
	sample := Sample{
		ID:     "late",
		Source: SourceAgent,
		Time:   time.Now(),
	}
	assert.ErrorIs(t, first.AddSample(ctx, sample, nil), eventjournal.ErrClosed)
	assert.ErrorIs(t, first.Flush(ctx), eventjournal.ErrClosed)
	store.maintain(ctx)
	require.NoError(t, next.Flush(ctx))
	assert.Empty(t, collect(t, next.Samples(ctx, time.Time{})))
}

// A blocked append outlives its caller. The next user of this stream must see the
// complete append, even if the caller released the recorder without flushing.
func TestStore_CanceledAppend(t *testing.T) {
	for name, run := range map[string]func(context.Context, *Store, *Recorder) error{
		"same policy": func(ctx context.Context, store *Store, old *Recorder) error {
			next, err := store.Record(ctx, old.Job, DefaultPolicy())
			if err == nil {
				next.Release()
			}
			return err
		},
		"new policy": func(ctx context.Context, store *Store, old *Recorder) error {
			policy := DefaultPolicy()
			policy.MaxDuration /= 2
			next, err := store.Record(ctx, old.Job, policy)
			if err == nil {
				next.Release()
			}
			return err
		},
		"maintenance": func(ctx context.Context, store *Store, old *Recorder) error {
			return store.maintainStream(ctx, streamName(old.Job))
		},
		"inventory": func(ctx context.Context, _ *Store, old *Recorder) error {
			_, err := old.Inventory(ctx)
			return err
		},
		"reader": func(ctx context.Context, _ *Store, old *Recorder) error {
			return old.Stream.Flush(ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				store := newTestStore(t, t.TempDir())
				old := newTestRecorder(t, store, "local", DefaultPolicy())
				at := time.Now()
				sample := Sample{
					ID:         "first",
					Time:       at,
					ServerTime: at,
					Source:     SourceAgent,
				}
				blocked, resume := make(chan struct{}), make(chan struct{})
				writeCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				result := make(chan error, 1)
				go func() {
					result <- old.use(writeCtx, func(w *journalWriter) error {
						close(blocked)
						<-resume
						return w.Write(&row{
							job:    old.Job,
							sample: &sample,
						})
					})
				}()
				<-blocked
				cancel()
				require.ErrorIs(t, <-result, context.Canceled)
				old.Release()

				waiting, stop := context.WithTimeout(ctx, time.Second)
				defer stop()
				assert.ErrorIs(t, run(waiting, store, old), context.DeadlineExceeded)
				other := newTestRecorder(t, store, "other", DefaultPolicy())
				other.Release()
				close(resume)
				require.NoError(t, run(ctx, store, old))
				last, err := old.LastSample(ctx)
				require.NoError(t, err)
				require.NotNil(t, last)
				assert.Equal(t, sample.ID, last.ID)
			})
		})
	}
}

func TestStore_RecordDuringRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		root := t.TempDir()
		first := newTestStore(t, root)
		newTestRecorder(t, first, "local", DefaultPolicy()).Release()
		require.NoError(t, first.Finalize(ctx))

		// Pause startup maintenance while it opens the empty stream. The
		// recorder waiting on that stream must retry after its removal.
		store := newTestStore(t, root)
		blocked, resume := make(chan struct{}), make(chan struct{})
		pause := sync.OnceFunc(func() {
			close(blocked)
			<-resume
		})
		store.restrict = func(dir string) error {
			pause()
			return restrictDir(dir)
		}
		cleaned := make(chan error, 1)
		go func() { cleaned <- store.maintainStream(ctx, streamName("local")) }()
		<-blocked
		done := make(chan error, 1)
		go func() {
			r, err := store.Record(ctx, "local", DefaultPolicy())
			if err == nil {
				defer r.Release()
				at := time.Now()
				err = r.AddSample(ctx, Sample{
					ID:         "first",
					Time:       at,
					ServerTime: at,
					Source:     SourceAgent,
				}, nil)
			}
			done <- err
		}()
		synctest.Wait()
		close(resume)
		require.NoError(t, <-cleaned)
		require.NoError(t, <-done)
		store.maintain(ctx)
		streams, err := store.Streams()
		require.NoError(t, err)
		require.Len(t, streams, 1)
		last, err := streams[0].LastSample(ctx)
		require.NoError(t, err)
		require.NotNil(t, last)
		assert.Equal(t, "first", last.ID)
	})
}

func TestStore_ReducedSizeLimit(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	store := newTestStore(t, root)
	policy := DefaultPolicy()
	// Use a few small archives to exercise the same size policy as larger streams.
	policy.RotationDuration = time.Second
	const samples = 6
	const reducedSize = 24 << 20
	seed := func(job string) *Recorder {
		t.Helper()
		r := newTestRecorder(t, store, job, policy)
		defer r.Release()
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
	r.Release()
	require.NoError(t, store.Finalize(ctx))

	// Model a shutdown between saving the smaller policy and opening the
	// writer. A retired job has no recorder to enforce that policy on restart.
	require.NoError(t, savePolicy(retired.Dir(), storedPolicy{
		Version: policyVersion,
		Job:     retired.Job,
		Policy:  policy,
	}))
	restarted := newTestStore(t, root)
	restarted.maintain(ctx)
	streams, err := restarted.Streams()
	require.NoError(t, err)
	require.Len(t, streams, 2)
	for _, stream := range streams {
		checkLimit(stream)
	}
}

func TestRetiredPolicyRetry(t *testing.T) {
	const day = 24 * time.Hour
	for name, tc := range map[string]struct {
		policyAge time.Duration
		sampleAge time.Duration
		expired   bool
	}{
		"short": {policyAge: day, sampleAge: 2 * day, expired: true},
		"long":  {policyAge: 60 * day, sampleAge: 45 * day},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			store := newTestStore(t, root)
			policy := DefaultPolicy()
			policy.MaxDuration = 60 * day
			r := newTestRecorder(t, store, "retired", policy)
			at := time.Now().Add(-tc.sampleAge)
			require.NoError(t, r.AddSample(ctx, Sample{
				ID:         "first",
				Time:       at,
				ServerTime: at,
				Source:     SourceAgent,
			}, nil))
			r.Release()
			require.NoError(t, store.Finalize(ctx))

			policy.MaxDuration = tc.policyAge
			stored := storedPolicy{
				Version: policyVersion,
				Job:     r.Job,
				Policy:  policy,
			}
			require.NoError(t, savePolicy(r.Dir(), stored))
			path := filepath.Join(r.Dir(), policyName)
			saved := filepath.Join(root, "saved-policy")
			require.NoError(t, os.Rename(path, saved))
			// A nonregular file yields a deterministic read error on every platform.
			require.NoError(t, os.Mkdir(path, 0o750))

			restarted := newTestStore(t, root)
			assert.Error(t, restarted.maintainStream(ctx, streamName(r.Job)))
			_, err := (&Stream{
				dir:   r.Dir(),
				store: restarted,
			}).Inventory(ctx)
			assert.ErrorIs(t, err, errJournalReplaced, "maintenance must leave the writer closed")
			last, err := r.LastSample(ctx)
			require.NoError(t, err)
			assert.NotNil(t, last, "unreadable policy cannot cause eviction")

			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Rename(saved, path))
			require.NoError(t, restarted.maintainStream(ctx, streamName(r.Job)))
			if tc.expired {
				assert.NoDirExists(t, r.Dir())
			} else {
				last, err = r.LastSample(ctx)
				require.NoError(t, err)
				require.NotNil(t, last)
				assert.Equal(t, "first", last.ID)
			}
		})
	}
}

func TestRetiredPolicyAfterFailedSave(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t, t.TempDir())
	policy := DefaultPolicy()
	r := newTestRecorder(t, store, "retired", policy)
	at := time.Now().Add(-48 * time.Hour)
	require.NoError(t, r.AddSample(ctx, Sample{
		ID: "retained", Source: SourceAgent, Time: at, ServerTime: at,
	}, nil))
	require.NoError(t, r.Flush(ctx))
	r.Release()

	// Force a save error. A replacement can be visible even when the final
	// directory sync fails, so leave a valid new policy before maintenance.
	path := filepath.Join(r.Dir(), policyName)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o750))
	policy.MaxDuration = 24 * time.Hour
	_, err := store.Record(ctx, r.Job, policy)
	require.ErrorContains(t, err, "save the limits")
	require.NoError(t, os.Remove(path))
	require.NoError(t, savePolicy(r.Dir(), storedPolicy{Version: policyVersion, Job: r.Job, Policy: policy}))
	require.NoError(t, store.maintainStream(ctx, streamName(r.Job)))
	assert.NoDirExists(t, r.Dir(), "retirement must honor the new one-day limit on disk")
}

func TestRetiredPolicyFallback(t *testing.T) {
	for name, policyData := range map[string][]byte{
		"missing":   nil,
		"malformed": []byte("{"),
		"oversized": bytes.Repeat([]byte(" "), maxPolicySize+1),
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			store := newTestStore(t, root)
			policy := DefaultPolicy()
			policy.MaxDuration *= 2
			r := newTestRecorder(t, store, "retired", policy)
			require.NoError(t, r.AddSample(ctx, Sample{
				ID:     "first",
				Time:   time.Now().Add(-policy.MaxDuration * 3 / 4),
				Source: SourceAgent,
			}, nil))
			r.Release()
			require.NoError(t, store.Finalize(ctx))

			path := filepath.Join(r.Dir(), policyName)
			if policyData == nil {
				require.NoError(t, os.Remove(path))
			} else {
				require.NoError(t, os.WriteFile(path, policyData, 0o640))
			}
			restarted := newTestStore(t, root)
			require.NoError(t, restarted.maintainStream(ctx, streamName(r.Job)))
			assert.NoDirExists(t, r.Dir())
		})
	}
}

func TestStore_RetirementPreservesUnknownFiles(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t, t.TempDir())
	recorder := newTestRecorder(t, store, "local", DefaultPolicy())
	recorder.Release()

	path := filepath.Join(recorder.Dir(), policyName+".unowned")
	require.NoError(t, os.WriteFile(path, []byte("preserve"), 0o600))
	require.NoError(t, store.maintainStream(ctx, streamName(recorder.Job)))
	assert.FileExists(t, filepath.Join(recorder.Dir(), policyName))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "preserve", string(data))
	inventory, err := recorder.Inventory(ctx)
	require.NoError(t, err)
	assert.Zero(t, inventory.Summary().Rows)

	require.NoError(t, os.Remove(path))
	require.NoError(t, store.maintainStream(ctx, streamName(recorder.Job)))
	assert.NoDirExists(t, recorder.Dir())
}

func TestStore_FailedHandoff(t *testing.T) {
	ctx := t.Context()
	store := newTestStore(t, t.TempDir())
	first := newTestRecorder(t, store, "local", DefaultPolicy())
	require.NoError(t, first.add(ctx, &row{}), "failure happens after queuing")
	first.Release()

	_, err := store.Record(ctx, "local", DefaultPolicy())
	require.ErrorContains(t, err, "empty session history row")
	_, err = first.Inventory(ctx)
	require.ErrorIs(t, err, errJournalReplaced)

	next := newTestRecorder(t, store, "local", DefaultPolicy())
	defer next.Release()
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

	r.Release()
	store.maintain(ctx)
	require.NoDirExists(t, r.Dir())
	_, err = r.Inventory(ctx)
	assert.ErrorIs(t, err, errJournalReplaced)
	assert.NoDirExists(t, r.Dir())
}

func TestStore_CanceledShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTestStore(t, t.TempDir())
		blocked, resume := make(chan struct{}), make(chan struct{})
		store.restrict = func(string) error {
			close(blocked)
			<-resume
			return context.Canceled
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := store.Record(ctx, "local", DefaultPolicy())
			result <- err
		}()
		<-blocked
		cancel()
		assert.ErrorIs(t, <-result, context.Canceled)
		deadline, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		assert.ErrorIs(t, store.Finalize(deadline), context.DeadlineExceeded)
		close(resume)
		require.NoError(t, store.Finalize(t.Context()))
	})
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
	close(store.running)
	b.Cleanup(func() { require.NoError(b, store.Finalize(context.Background())) })
	ctx := b.Context()
	recorder, err := store.Record(ctx, "local", DefaultPolicy())
	require.NoError(b, err)
	defer recorder.Release()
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
