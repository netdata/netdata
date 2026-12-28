// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testJobPolicy() Policy {
	return Policy{
		MaxSize:     2 << 30,
		MaxDuration: 30 * 24 * time.Hour,
	}
}

func testJobConfig(t *testing.T, root string) JobStoreConfig[*testEvent] {
	t.Helper()
	state := t.TempDir()
	return JobStoreConfig[*testEvent]{
		Root:   root,
		Source: testSource,
		Host: NewHostIdentity(func() HostConfig {
			return HostConfig{
				StateDir: state,
			}
		}),
		DefaultPolicy: testJobPolicy(),
		NewEncoder:    func() Encoder[*testEvent] { return inventoryTestEncoder{} },
	}
}

func newTestJobStore(t *testing.T, root string) *JobStore[*testEvent] {
	t.Helper()
	store := NewJobStore(testJobConfig(t, root))
	close(store.running)
	t.Cleanup(func() { assert.NoError(t, store.Finalize(context.Background())) })
	return store
}

func newTestJobRecorder(t *testing.T, s *JobStore[*testEvent], job string, p Policy) *JobRecorder[*testEvent] {
	t.Helper()
	r, err := s.Record(t.Context(), job, p)
	require.NoError(t, err)
	return r
}

// A blocked append outlives its caller. The next user of this stream must see the
// complete append, even if the caller released the recorder without flushing.
func TestJobStore_CanceledAppend(t *testing.T) {
	for name, run := range map[string]func(context.Context, *JobStore[*testEvent], *JobRecorder[*testEvent]) error{
		"same policy": func(ctx context.Context, store *JobStore[*testEvent], old *JobRecorder[*testEvent]) error {
			next, err := store.Record(ctx, old.Stream.Job, testJobPolicy())
			if err == nil {
				return next.Release(ctx)
			}
			return err
		},
		"new policy": func(ctx context.Context, store *JobStore[*testEvent], old *JobRecorder[*testEvent]) error {
			policy := testJobPolicy()
			policy.MaxDuration /= 2
			next, err := store.Record(ctx, old.Stream.Job, policy)
			if err == nil {
				return next.Release(ctx)
			}
			return err
		},
		"inventory": func(ctx context.Context, _ *JobStore[*testEvent], old *JobRecorder[*testEvent]) error {
			_, err := old.Stream.Inventory(ctx)
			return err
		},
		"reader": func(ctx context.Context, _ *JobStore[*testEvent], old *JobRecorder[*testEvent]) error {
			return old.Stream.Flush(ctx)
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				store := newTestJobStore(t, t.TempDir())
				old := newTestJobRecorder(t, store, "local", testJobPolicy())
				blocked, resume := make(chan struct{}), make(chan struct{})
				writeCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				result := make(chan error, 1)
				go func() {
					result <- old.use(writeCtx, func(w *Writer[*testEvent]) error {
						close(blocked)
						<-resume
						return w.Write(newTestEvent("first"))
					})
				}()
				<-blocked
				cancel()
				require.ErrorIs(t, <-result, context.Canceled)
				require.ErrorIs(t, old.Release(writeCtx), context.Canceled)

				waiting, stop := context.WithTimeout(ctx, time.Second)
				defer stop()
				assert.ErrorIs(t, run(waiting, store, old), context.DeadlineExceeded)
				other := newTestJobRecorder(t, store, "other", testJobPolicy())
				require.NoError(t, other.Release(t.Context()))
				close(resume)
				require.NoError(t, run(ctx, store, old))
				inv, err := old.Stream.Inventory(ctx)
				require.NoError(t, err)
				assert.EqualValues(t, 1, inv.Summary().Rows)
			})
		})
	}
}

func TestJobStore_RecordDuringRemoval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		root := t.TempDir()
		first := newTestJobStore(t, root)
		newTestJobRecorder(t, first, "local", testJobPolicy()).Release(t.Context())
		require.NoError(t, first.Finalize(ctx))

		// Pause startup maintenance while it opens the empty stream. The
		// recorder waiting on that stream must retry after its removal.
		store := newTestJobStore(t, root)
		blocked, resume := make(chan struct{}), make(chan struct{})
		pause := sync.OnceFunc(func() {
			close(blocked)
			<-resume
		})
		store.cfg.RestrictRoot = func(dir string) error {
			pause()
			return nil
		}
		cleaned := make(chan error, 1)
		go func() { cleaned <- store.maintainStream(ctx, JobStreamName("local")) }()
		<-blocked
		done := make(chan error, 1)
		go func() {
			r, err := store.Record(ctx, "local", testJobPolicy())
			if err == nil {
				err = errors.Join(r.Write(ctx, newTestEvent("first")), r.Release(ctx))
			}
			done <- err
		}()
		synctest.Wait()
		close(resume)
		require.NoError(t, <-cleaned)
		require.NoError(t, <-done)
		require.NoError(t, store.Maintain(ctx))
		streams, err := store.Streams()
		require.NoError(t, err)
		require.Len(t, streams, 1)
		inv, err := streams[0].Inventory(ctx)
		require.NoError(t, err)
		assert.EqualValues(t, 1, inv.Summary().Rows)
	})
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
			store := newTestJobStore(t, root)
			policy := testJobPolicy()
			policy.MaxDuration = 60 * day
			r := newTestJobRecorder(t, store, "retired", policy)
			at := time.Now().Add(-tc.sampleAge)
			require.NoError(t, r.Write(ctx, &testEvent{
				message:  "first",
				realtime: at.UnixMicro(),
			}))
			require.NoError(t, r.Release(t.Context()))
			before, err := r.Stream.Inventory(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, before.Summary().Rows)

			policy.MaxDuration = tc.policyAge
			stored := storedPolicy{
				Version: policyVersion,
				Job:     r.Stream.Job,
				Policy:  policy,
			}
			require.NoError(t, savePolicy(r.Stream.Dir(), stored))
			path := filepath.Join(r.Stream.Dir(), policyName)
			saved := filepath.Join(root, "saved-policy")
			require.NoError(t, os.Rename(path, saved))
			// A nonregular file yields a deterministic read error on every platform.
			require.NoError(t, os.Mkdir(path, 0o750))

			// A failed policy read leaves the previously confirmed archive unchanged.
			require.ErrorContains(t, store.Maintain(ctx), "read the limits")
			assert.NoError(t, r.Stream.Flush(ctx))
			after, err := r.Stream.Inventory(ctx)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			require.NoError(t, store.Finalize(ctx))

			// After a restart there is no prior confirmation to preserve.
			restarted := newTestJobStore(t, root)
			assert.Error(t, restarted.maintainStream(ctx, JobStreamName(r.Stream.Job)))
			streams, err := restarted.Streams()
			require.NoError(t, err)
			require.Len(t, streams, 1)
			_, err = streams[0].Inventory(ctx)
			assert.ErrorIs(t, err, ErrJournalReplaced)
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Rename(saved, path))
			require.NoError(t, restarted.maintainStream(ctx, JobStreamName(r.Stream.Job)))
			if tc.expired {
				assert.NoDirExists(t, r.Stream.Dir())
			} else {
				inv, err := streams[0].Inventory(ctx)
				require.NoError(t, err)
				assert.EqualValues(t, 1, inv.Summary().Rows)
			}
		})
	}
}

func TestRetiredPolicyAfterFailedOpen(t *testing.T) {
	ctx := t.Context()
	store := newTestJobStore(t, t.TempDir())
	policy := testJobPolicy()
	r := newTestJobRecorder(t, store, "retired", policy)
	at := time.Now().Add(-48 * time.Hour)
	require.NoError(t, r.Write(ctx, &testEvent{
		message:  "retained",
		realtime: at.UnixMicro(),
	}))
	require.NoError(t, r.Flush(ctx))
	require.NoError(t, r.Release(t.Context()))

	// A failed open must not leave the old policy cached for maintenance.
	path := filepath.Join(r.Stream.Dir(), policyName)
	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Mkdir(path, 0o750))
	policy.MaxDuration = 24 * time.Hour
	_, err := store.Record(ctx, r.Stream.Job, policy)
	require.ErrorContains(t, err, "read the limits")
	require.NoError(t, os.Remove(path))
	require.NoError(
		t,
		savePolicy(r.Stream.Dir(), storedPolicy{
			Version: policyVersion,
			Job:     r.Stream.Job,
			Policy:  policy,
		}),
	)
	require.NoError(t, store.maintainStream(ctx, JobStreamName(r.Stream.Job)))
	assert.NoDirExists(t, r.Stream.Dir(), "retirement must honor the new one-day limit on disk")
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
			store := newTestJobStore(t, root)
			policy := testJobPolicy()
			policy.MaxDuration *= 2
			r := newTestJobRecorder(t, store, "retired", policy)
			require.NoError(
				t,
				r.Write(
					ctx,
					&testEvent{
						message:  "first",
						realtime: time.Now().Add(-policy.MaxDuration * 3 / 4).UnixMicro(),
					},
				),
			)
			require.NoError(t, r.Release(t.Context()))
			require.NoError(t, store.Finalize(ctx))

			path := filepath.Join(r.Stream.Dir(), policyName)
			if policyData == nil {
				require.NoError(t, os.Remove(path))
			} else {
				require.NoError(t, os.WriteFile(path, policyData, 0o640))
			}
			restarted := newTestJobStore(t, root)
			require.NoError(t, restarted.maintainStream(ctx, JobStreamName(r.Stream.Job)))
			assert.NoDirExists(t, r.Stream.Dir())
		})
	}
}

func TestJobStore_RetirementPreservesUnknownFiles(t *testing.T) {
	ctx := t.Context()
	store := newTestJobStore(t, t.TempDir())
	recorder := newTestJobRecorder(t, store, "local", testJobPolicy())
	require.NoError(t, recorder.Release(t.Context()))

	path := filepath.Join(recorder.Stream.Dir(), policyName+".unowned")
	require.NoError(t, os.WriteFile(path, []byte("preserve"), 0o600))
	require.NoError(t, store.maintainStream(ctx, JobStreamName(recorder.Stream.Job)))
	assert.FileExists(t, filepath.Join(recorder.Stream.Dir(), policyName))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "preserve", string(data))
	inventory, err := recorder.Stream.Inventory(ctx)
	require.NoError(t, err)
	assert.Zero(t, inventory.Summary().Rows)

	require.NoError(t, os.Remove(path))
	require.NoError(t, store.maintainStream(ctx, JobStreamName(recorder.Stream.Job)))
	assert.NoDirExists(t, recorder.Stream.Dir())
}

func TestJobStore_CanceledShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newTestJobStore(t, t.TempDir())
		blocked, resume := make(chan struct{}), make(chan struct{})
		store.cfg.RestrictRoot = func(string) error {
			close(blocked)
			<-resume
			return context.Canceled
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := store.Record(ctx, "local", testJobPolicy())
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

func TestAwait_Panic(t *testing.T) {
	assert.ErrorContains(t, await(t.Context(), func() error { panic("bug") }), "internal error")
}

func TestJobStreamName(t *testing.T) {
	seen := make(map[string]string)
	for _, job := range []string{"prod", "Prod", "PROD", "con", "a.b", "a_b", "", strings.Repeat("x", 300), "Ж"} {
		name := JobStreamName(job)
		assert.Regexp(t, `^[a-z0-9_-]{0,24}-[0-9a-f]{8}$`, name)
		assert.Empty(t, seen[name], "%q and %q", job, seen[name])
		seen[name] = job
	}
}

func TestJobStore_RestrictedRoot(t *testing.T) {
	root := t.TempDir()
	store := newTestJobStore(t, root)
	var restricted []string
	store.cfg.RestrictRoot = func(dir string) error {
		restricted = append(restricted, dir)
		return errors.New("access denied")
	}
	_, err := store.Record(t.Context(), "local", testJobPolicy())
	assert.ErrorContains(t, err, "access denied")
	assert.Equal(t, []string{root}, restricted)
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	assert.Empty(t, entries)
	require.NoError(t, store.Maintain(t.Context()))
	assert.Empty(t, store.streams, "the failed first open left no directory to maintain")

	// The process starts again and finds a stream.
	dir := filepath.Join(root, JobStreamName("local"))
	require.NoError(t, savePolicy(dir, storedPolicy{
		Version: policyVersion,
		Job:     "local",
		Policy:  testJobPolicy(),
	}))
	require.ErrorContains(t, store.Maintain(t.Context()), "access denied")
	entries, err = os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	assert.Equal(t, policyName, entries[0].Name())
}

func TestJobStore_PolicyRequiresLease(t *testing.T) {
	root := t.TempDir()
	p := testJobPolicy()
	owner := newTestJobRecorder(t, newTestJobStore(t, root), "local", p)
	contender := newTestJobStore(t, root)
	shorter := p
	shorter.MaxDuration /= 2
	_, err := contender.Record(t.Context(), "local", shorter)
	require.ErrorIs(t, err, ErrStreamBusy)
	saved, err := readPolicy(owner.Stream.Dir())
	require.NoError(t, err)
	assert.Equal(t, p, saved.Policy)
}

func TestJobStore_ClosedRetention(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		store := NewJobStore(testJobConfig(t, t.TempDir()))
		go store.Run(ctx)
		defer func() {
			cancel()
			synctest.Wait()
			assert.NoError(t, store.Finalize(t.Context()))
		}()
		synctest.Wait()
		p := testJobPolicy()
		p.MaxDuration = 24 * time.Hour
		rec := newTestJobRecorder(t, store, "retired", p)
		live := newTestJobRecorder(t, store, "live", p)
		at := time.Now().Add(-p.MaxDuration + 90*time.Minute)
		require.NoError(t, rec.Write(ctx, &testEvent{
			message:  "old",
			realtime: at.UnixMicro(),
		}))
		stopped, stop := context.WithCancel(ctx)
		stop()
		_ = rec.Release(stopped)
		checkClosed := func() {
			t.Helper()
			synctest.Wait()
			inv, err := rec.Stream.Inventory(ctx)
			require.NoError(t, err)
			require.EqualValues(t, 1, inv.Summary().Rows)
			require.Nil(t, rec.slot.writer)
			require.Nil(t, rec.slot.owner.Load())
			lease, err := lockStream(rec.Stream.Dir())
			require.NoError(t, err)
			require.NoError(t, lease.Unlock(streamLockName))
			_, err = lockStream(live.Stream.Dir())
			require.ErrorIs(t, err, ErrStreamBusy)
		}
		checkClosed()
		time.Sleep(time.Hour)
		checkClosed()
		time.Sleep(time.Hour)
		synctest.Wait()
		require.NoDirExists(t, rec.Stream.Dir())
		require.NoError(
			t,
			store.maintainStream(ctx, JobStreamName(rec.Stream.Job)),
			"another pass already retired this directory",
		)
		require.NoDirExists(t, rec.Stream.Dir())
		require.NoError(t, live.Write(ctx, newTestEvent("new")))
		require.NoError(t, live.Flush(ctx))
	})
}

func TestJobStore_CanceledReactivation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	store := newTestJobStore(t, t.TempDir())
	rec := newTestJobRecorder(t, store, "retired", testJobPolicy())
	require.NoError(t, rec.Write(ctx, newTestEvent("kept")))
	require.NoError(t, rec.Release(ctx))
	// Stop the job between claiming the directory and opening the journal.
	store.cfg.RestrictRoot = func(string) error {
		cancel()
		return nil
	}
	_, err := store.Record(ctx, "retired", testJobPolicy())
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, rec.Stream.Flush(t.Context()))
	inv, err := rec.Stream.Inventory(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 1, inv.Summary().Rows)
}

func TestJobStore_FailedIdleWriter(t *testing.T) {
	for _, detect := range []string{"producer", "maintenance"} {
		t.Run(detect, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				store := newTestJobStore(t, t.TempDir())
				p := testJobPolicy()
				p.RotationDuration = time.Second
				rec := newTestJobRecorder(t, store, "idle", p)
				require.NoError(t, rec.Write(ctx, newTestEvent("first")))
				active, err := rec.Stream.Inventory(ctx)
				require.NoError(t, err)
				require.Len(t, active.Files, 1)
				// A temporary inventory error stops the worker between producer cycles.
				obstruction := filepath.Join(filepath.Dir(active.Files[0].Path), testSource+".journal.notes")
				require.NoError(t, os.WriteFile(obstruction, []byte("invalid"), 0o600))
				time.Sleep(2 * time.Second)
				synctest.Wait()
				failure := rec.slot.writer.failure()
				require.Error(t, failure)
				require.NoError(t, os.Remove(obstruction))
				if detect == "producer" {
					_, err = rec.Open(ctx)
				} else {
					err = store.Maintain(ctx)
				}
				require.ErrorIs(t, err, failure)
				lease, err := lockStream(rec.Stream.Dir())
				require.NoError(t, err)
				require.NoError(t, lease.Unlock(streamLockName))
				if detect == "maintenance" {
					// Even a silent producer has bounded retention.
					time.Sleep(p.MaxDuration + time.Second)
					require.NoError(t, store.Maintain(ctx))
					require.Empty(t, streamFiles(t, rec.Stream.Dir()))
					require.DirExists(t, rec.Stream.Dir())
				}
				reopened, err := rec.Open(ctx)
				require.NoError(t, err)
				require.True(t, reopened)
				require.NoError(t, rec.Write(ctx, newTestEvent("resumed")))
				require.NoError(t, rec.Flush(ctx))
				assert.Contains(t, streamMessages(t, rec.Stream.Dir()), "resumed")
			})
		})
	}
}

func TestJobStore_BusyJobDoesNotDelayExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		store := newTestJobStore(t, t.TempDir())
		recorder := newTestJobRecorder(t, store, "a", testJobPolicy())
		retired := newTestJobRecorder(t, store, "b", testJobPolicy())
		require.NoError(t, retired.Release(ctx))
		blocked, resume := make(chan struct{}), make(chan struct{})
		defer close(resume)
		go func() {
			_ = recorder.use(ctx, func(w *Writer[*testEvent]) error {
				close(blocked)
				<-resume
				return w.Write(newTestEvent("pending"))
			})
		}()
		<-blocked
		deadline, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		require.NoError(t, store.Maintain(deadline))
		require.NoDirExists(t, retired.Stream.Dir())
	})
}

func TestJobStore_PreserveUnrelatedFiles(t *testing.T) {
	store := newTestJobStore(t, t.TempDir())
	r := newTestJobRecorder(t, store, "local", testJobPolicy())
	require.NoError(t, r.Release(t.Context()))
	dir := r.Stream.Dir()
	machine := filepath.Join(dir, newTestHost().MachineID().String())
	unrelated := filepath.Join(dir, "other")
	require.NoError(t, os.MkdirAll(machine, 0o750))
	require.NoError(t, os.MkdirAll(unrelated, 0o750))
	paths := []string{
		filepath.Join(unrelated, "damaged-"+testSource+".journal.1"),
		filepath.Join(machine, "damaged-notes.1"),
		filepath.Join(machine, "damaged-another.journal.1"),
		filepath.Join(machine, "deleted-notes"),
		filepath.Join(machine, "deleted-another.journal.1"),
	}
	for _, path := range paths {
		require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	}
	require.NoError(t, store.Maintain(t.Context()))
	for _, path := range paths {
		assert.FileExists(t, path)
	}
}

func TestJobStore_AmbiguousCandidate(t *testing.T) {
	store := newTestJobStore(t, t.TempDir())
	r := newTestJobRecorder(t, store, "job", testJobPolicy())
	require.NoError(t, r.Release(t.Context()))
	machine := filepath.Join(r.Stream.Dir(), newTestHost().MachineID().String())
	require.NoError(t, os.MkdirAll(machine, 0o750))
	path := filepath.Join(machine, testSource+".journal.notes")
	require.NoError(t, os.WriteFile(path, []byte("keep"), 0o600))
	// The SDK treats it as a candidate, but it isn't an owned journal.
	assert.Error(t, store.Maintain(t.Context()))
	assert.FileExists(t, path)
	assert.ErrorIs(t, r.Stream.Flush(t.Context()), ErrJournalReplaced, "recovery failed after policy resolution")
}

func TestJobStore_UnknownDirectory(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "unrelated", "policy.json")
	require.NoError(t, os.Mkdir(filepath.Dir(p), 0o750))
	require.NoError(t, os.WriteFile(p, []byte("keep"), 0o600))
	store := newTestJobStore(t, root)
	require.NoError(t, store.Maintain(t.Context()))
	assert.FileExists(t, p)
	assert.False(t, store.Available())
}

func TestJobStore_AbandonedWriter(t *testing.T) {
	for _, changed := range []bool{false, true} {
		ctx := t.Context()
		root := t.TempDir()
		rec := newTestJobRecorder(t, newTestJobStore(t, root), "job", testJobPolicy())
		row := newTestEvent("first")
		require.NoError(t, rec.Write(ctx, row))
		active, err := rec.Stream.Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, active.Files, 1)
		require.True(t, active.Files[0].Active)

		// The next process may run on another machine after an unclean stop.
		next := newTestJobStore(t, copyOpenStream(t, root))
		require.NoError(t, rec.Release(ctx))
		if changed {
			next.cfg.Host = newHostIdentity(
				func() HostConfig { return HostConfig{} },
				func(HostConfig) (Host, error) { return newTestHost(), nil },
			)
		}
		require.NoError(t, next.Maintain(ctx))
		streams, err := next.Streams()
		require.NoError(t, err)
		require.Len(t, streams, 1)
		closed, err := streams[0].Inventory(ctx)
		require.NoError(t, err)
		require.Len(t, closed.Files, 1)
		require.False(t, closed.Files[0].Active)
		require.Equal(t, active.Summary().LastJournalUsec, closed.Summary().LastJournalUsec)

		// A backfilled row must advance the cursor even though it predates the first.
		rec = newTestJobRecorder(t, next, "job", testJobPolicy())
		require.NoError(
			t,
			rec.Write(ctx, &testEvent{
				message:  "later",
				realtime: row.realtime - time.Minute.Microseconds(),
			}),
		)
		require.NoError(t, rec.Release(ctx))
		resumed, err := streams[0].Inventory(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 2, resumed.Summary().Rows)
		require.Greater(t, resumed.Summary().LastJournalUsec, closed.Summary().LastJournalUsec)
	}
}
