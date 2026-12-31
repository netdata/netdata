// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"context"
	"encoding/json"
	"iter"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestStream_Rows(t *testing.T) {
	at := time.Now().Add(-time.Minute).Truncate(time.Microsecond)
	server := Server{
		Name:  `HOST\SQL`,
		Start: "2026-12-01T10:00:00.123",
	}
	blocker := Session{
		ID:               51,
		LoginTime:        time.Date(2026, 12, 1, 11, 0, 0, 3e6, time.UTC),
		Role:             RoleRootBlocker,
		Head:             HeadSession,
		RootBlocker:      RootBlockerSelf,
		Application:      "app",
		Host:             "client",
		Login:            "login",
		ClientAddress:    "192.0.2.1",
		Database:         "db",
		Status:           "sleeping",
		BlockedSessions:  1,
		LongestWait:      12 * time.Second,
		WaitedFor:        "Lock, Memory",
		OpenTransactions: 1,
		TransactionID:    77,
		TransactionStart: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC),
		Query:            "UPDATE t\nSET v = 1",
	}
	waiting := Session{
		ID:   52,
		Role: RoleBlocked,
	}
	// SQL Server names the blocker, but it is not a session.
	orphan := Session{
		ID:                   53,
		Role:                 RoleBlocked,
		Head:                 HeadTransaction,
		GroupBlockedSessions: 2,
		BlockedSessions:      2,
		LongestWait:          20 * time.Second,
	}

	sample := Sample{
		ID:              "a1",
		Source:          SourceAgent,
		Time:            at,
		Interval:        10 * time.Second,
		Server:          server,
		ServerTime:      time.Date(2026, 12, 1, 13, 0, 0, 1000, time.UTC),
		Sessions:        5,
		Heads:           2,
		BlockedSessions: 2,
		Threshold: Threshold{
			Known: true,
		},
	}
	// It is written later, for a time before the other sample.
	reported := sample
	reported.ID, reported.Source, reported.Time = "r1", SourceReport, at.Add(-time.Hour)
	reported.Threshold = Threshold{}
	reported.Sessions, reported.Heads, reported.BlockedSessions = 1, 0, 0
	failure := Failure{
		Time:        at.Add(time.Second),
		Reason:      "timeout",
		ErrorNumber: 300,
	}
	gap := Gap{
		Time:       at.Add(2 * time.Second),
		From:       at.Add(-2 * time.Hour),
		To:         at.Add(-time.Hour),
		Server:     server,
		ServerFrom: at.Add(-3 * time.Hour).UTC(),
		ServerTo:   at.Add(-2 * time.Hour).UTC(),
		Result:     GapIncomplete,
		Samples:    3,
		Threshold: Threshold{
			Duration: 20 * time.Second,
			Known:    true,
		},
		MinWait: 40 * time.Second,
		Reason:  "too many reports",
	}

	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	ctx := t.Context()
	require.NoError(t, recorder.AddSample(ctx, sample, []Session{blocker, waiting, orphan}))
	require.NoError(t, recorder.AddSample(ctx, reported, []Session{waiting}))
	require.NoError(t, recorder.AddFailure(ctx, failure))
	require.NoError(t, recorder.AddGap(ctx, gap))
	require.NoError(t, recorder.Flush(ctx))

	sample.StoredSessions, reported.StoredSessions = 3, 1
	head := func(session Session) StoredSession {
		session.Role = ""
		return StoredSession{
			Event: EventSession,
			Sample: Sample{
				ID:         sample.ID,
				Source:     sample.Source,
				Time:       sample.Time,
				Interval:   sample.Interval,
				Server:     server,
				ServerTime: sample.ServerTime,
			},
			Session: session,
		}
	}
	assert.Equal(t, inUTC([]Sample{sample, reported}), inUTC(collect(t, recorder.Samples(ctx, time.Time{}))))
	assert.Equal(
		t,
		inUTC([]Sample{sample}),
		inUTC(collect(t, recorder.Samples(ctx, at))),
		"from the time of the sample",
	)
	assert.Equal(t, []StoredSession{head(blocker), head(orphan)}, collect(t, recorder.Heads(ctx, at)))
	reportRow := reported
	reportRow.Sessions, reportRow.StoredSessions = 0, 0
	assert.Equal(t, []StoredSession{
		{Event: EventSession, Sample: reportRow, Session: Session{
			ID: waiting.ID,
		}},
		{Event: EventSample, Sample: reported},
	}, collect(t, recorder.Reported(ctx, at)), "a session and its marker, by the time of writing")
	last, err := recorder.LastSample(ctx)
	require.NoError(t, err)
	require.NotNil(t, last)
	assert.Equal(t, "a1", last.ID)

	failures := collect(t, recorder.Failures(ctx, at))
	require.Len(t, failures, 1)
	assert.True(t, failure.Time.Equal(failures[0].Time))
	assert.Equal(t, failure.message(), failures[0].message())
	gaps := collect(t, recorder.Gaps(ctx, at.Add(-90*time.Minute)))
	require.Len(t, gaps, 1)
	for _, g := range []*Gap{&gap, &gaps[0]} {
		g.Time, g.From, g.To = g.Time.UTC(), g.From.UTC(), g.To.UTC()
	}
	assert.Equal(t, gap, gaps[0])
	assert.Empty(t, collect(t, recorder.Gaps(ctx, gap.To)))
}

func TestSession_BlockerID(t *testing.T) {
	login := time.Date(2026, 12, 1, 11, 0, 0, 456666700, time.UTC)
	for name, tc := range map[string]struct {
		top  Session
		want string
	}{
		"a session": {
			top: Session{
				ID:            51,
				Head:          HeadSession,
				LoginTime:     login.In(time.FixedZone("", 3600)),
				TransactionID: 7,
			},
			want: "Session 51 (login 2026-12-01 11:00:00.456 UTC)",
		},
		"a report has no login time": {
			top:  Session{ID: 51, Head: HeadSession, TransactionID: 7},
			want: "Session 51 (transaction 7)",
		},
		"only the number is known": {
			top:  Session{ID: 51, Head: HeadSession},
			want: "Session 51",
		},
		"not a session": {
			top:  Session{ID: 51, Head: HeadCircle, LoginTime: login},
			want: "circle",
		},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, tc.want, tc.top.BlockerID()) })
	}
}

func TestSession_Message(t *testing.T) {
	root := &Root{
		Session:     54,
		Application: "OrderService",
	}
	for name, tc := range map[string]struct {
		session Session
		want    string
	}{
		"waits for the root blocker": {
			session: Session{
				ID:        74,
				BlockedBy: "54",
				WaitTime:  14350 * time.Millisecond,
				Root:      root,
			},
			want: "Session 74 waits 14.35s for 54",
		},
		"waits for another session": {
			session: Session{
				ID:              74,
				Application:     "Checkout",
				Host:            "web-1",
				BlockedBy:       "66",
				WaitTime:        14350 * time.Millisecond,
				Root:            root,
				BlockedSessions: 2,
			},
			want: "Session 74 (Checkout, web-1) waits 14.35s for 66 (root blocker 54, OrderService) and blocks 2",
		},
		"root blocker without an application": {
			session: Session{
				ID:        74,
				BlockedBy: "66",
				WaitTime:  time.Second,
				Root: &Root{
					Session: 54,
				},
			},
			want: "Session 74 waits 1s for 66 (root blocker 54)",
		},
		"no session at the top": {
			session: Session{
				ID:        74,
				Host:      "web-1",
				BlockedBy: "66",
				WaitTime:  time.Second,
			},
			want: "Session 74 (web-1) waits 1s for 66",
		},
		"idle with an open transaction": {
			session: Session{
				ID:               59,
				Application:      "OrderService",
				Host:             "web-1",
				Status:           "sleeping",
				OpenTransactions: 1,
				BlockedSessions:  30,
				Query:            "SELECT 1",
			},
			want: "Session 59 (OrderService, web-1) is idle with an open transaction and blocks 30. " +
				"Its last query may not be the one that took the locks",
		},
		"idle with a lock of the session": {
			session: Session{
				ID:              59,
				Status:          "sleeping",
				BlockedSessions: 1,
			},
			want: "Session 59 is idle and blocks 1",
		},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.session.message())
		})
	}
}

func TestStore_Streams(t *testing.T) {
	policy := DefaultPolicy()
	policy.MaxDuration = 24 * time.Hour
	now := time.Now()
	oldSample := Sample{
		ID:     "old",
		Source: SourceAgent,
		Time:   now.Add(-25 * time.Hour),
	}
	newSample := Sample{
		ID:     "new",
		Source: SourceAgent,
		Time:   now,
	}

	tests := map[string]struct {
		samples []Sample
		damage  string // written to the policy file
		release bool
		want    []string
	}{
		"rows within the limit stay without a job": {
			samples: []Sample{oldSample, newSample},
			release: true,
			want:    []string{"Prod 1"},
		},
		"a stream without a job ends with its last row": {
			samples: []Sample{oldSample},
			release: true,
		},
		"a job keeps its empty stream": {
			samples: []Sample{oldSample},
			want:    []string{"Prod 1"},
		},
		"a damaged file does not hide the rows": {
			samples: []Sample{newSample},
			damage:  "{",
			release: true,
			want:    []string{eventjournal.JobStreamName("Prod 1")},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			store := newTestStore(t, root)
			recorder := newTestRecorder(t, store, "Prod 1", policy)
			for _, sample := range test.samples {
				require.NoError(t, recorder.AddSample(t.Context(), sample, nil))
			}
			require.NoError(t, store.Finalize(t.Context()))
			if test.damage != "" {
				require.NoError(
					t,
					os.WriteFile(filepath.Join(recorder.Dir(), "policy.json"), []byte(test.damage), 0o640),
				)
			}

			store = newTestStore(t, root)
			if !test.release {
				newTestRecorder(t, store, "Prod 1", policy)
			}
			require.NoError(t, store.Maintain(t.Context()))

			streams, err := store.Streams()
			require.NoError(t, err)
			var jobs []string
			for _, stream := range streams {
				jobs = append(jobs, stream.Job)
			}
			assert.Equal(t, test.want, jobs)
			assert.Equal(t, len(test.want) > 0, store.Available())
			if len(test.want) == 0 {
				assert.NoDirExists(t, recorder.Dir())
			}
		})
	}
}

func TestStore_Record(t *testing.T) {
	t.Run("nothing is written before the store runs", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "history")
		store := NewStore(root, testHost(t))
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		_, err := store.Record(ctx, "local", DefaultPolicy())
		assert.ErrorIs(t, err, context.DeadlineExceeded)
		assert.NoDirExists(t, root)
	})
	t.Run("new limits apply to the open stream", func(t *testing.T) {
		store := newTestStore(t, t.TempDir())
		recorder := newTestRecorder(t, store, "local", DefaultPolicy())
		old := Sample{
			ID:     "old",
			Source: SourceAgent,
			Time:   time.Now().Add(-48 * time.Hour),
		}
		require.NoError(t, recorder.AddSample(t.Context(), old, nil))
		require.NoError(t, recorder.Release(t.Context()))

		policy := DefaultPolicy()
		policy.MaxDuration = 24 * time.Hour
		recorder = newTestRecorder(t, store, "local", policy)
		assert.Empty(t, collect(t, recorder.Samples(t.Context(), time.Time{})))
		data, err := os.ReadFile(filepath.Join(recorder.Dir(), "policy.json"))
		require.NoError(t, err)
		var stored struct{ Policy eventjournal.Policy }
		require.NoError(t, json.Unmarshal(data, &stored))
		assert.Equal(t, policy, stored.Policy)
	})
	t.Run("a failed journal is opened again", func(t *testing.T) {
		store := newTestStore(t, t.TempDir())
		recorder := newTestRecorder(t, store, "local", DefaultPolicy())
		sample := Sample{
			ID:         "a",
			Time:       time.Now(),
			ServerTime: time.Now(),
			Source:     SourceAgent,
		}
		reopened, err := recorder.Open(t.Context())
		require.NoError(t, err)
		assert.False(t, reopened)

		require.NoError(t, recorder.add(t.Context(), &row{}), "the row is only queued")
		// A reader can discover a failed writer before the producer does.
		require.ErrorContains(t, recorder.Stream.Flush(t.Context()), "empty session history row")
		require.NoError(t, store.Maintain(t.Context()))
		assert.Equal(t, eventjournal.ErrJournalReplaced, recorder.AddSample(t.Context(), sample, nil))
		assert.Equal(t, eventjournal.ErrJournalReplaced, recorder.Flush(t.Context()), "the queued row is lost")

		reopened, err = recorder.Open(t.Context())
		require.NoError(t, err)
		assert.True(t, reopened)
		require.NoError(t, recorder.AddSample(t.Context(), sample, nil))
		require.NoError(t, recorder.Flush(t.Context()))
		assert.Len(t, collect(t, recorder.Samples(t.Context(), time.Time{})), 1)
	})
	t.Run("more rows than the queue holds", func(t *testing.T) {
		recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
		sessions := make([]Session, 3*queueCapacity)
		for i := range sessions {
			sessions[i] = Session{
				ID:              i + 1,
				Role:            RoleRootBlocker,
				Head:            HeadSession,
				BlockedSessions: 1,
			}
		}
		require.NoError(t, recorder.AddSample(t.Context(), Sample{
			ID:         "a",
			Time:       time.Now(),
			ServerTime: time.Now(),
			Source:     SourceAgent,
		}, sessions))
		require.NoError(t, recorder.Flush(t.Context()))
		assert.Len(t, collect(t, recorder.Heads(t.Context(), time.Time{})), len(sessions))
	})
	t.Run("a job that outlives the store", func(t *testing.T) {
		store := newTestStore(t, t.TempDir())
		recorder := newTestRecorder(t, store, "local", DefaultPolicy())
		require.NoError(t, store.Finalize(t.Context()))
		assert.ErrorIs(t, recorder.AddSample(t.Context(), Sample{
			Time: time.Now(),
		}, nil), eventjournal.ErrClosed)
		_, err := store.Record(t.Context(), "local", DefaultPolicy())
		assert.ErrorIs(t, err, eventjournal.ErrClosed)
	})
}

// The journal sets a damaged file aside and goes on without its rows.
func TestStore_DamagedJournal(t *testing.T) {
	root, now := t.TempDir(), time.Now().Truncate(time.Second)
	store := newTestStore(t, root)
	recorder := newTestRecorder(t, store, "Prod 1", DefaultPolicy())
	for seconds := 50; seconds >= 0; seconds -= 10 {
		require.NoError(t, recorder.AddSample(t.Context(), Sample{
			ID:              strconv.Itoa(seconds),
			Source:          SourceAgent,
			Time:            now.Add(-time.Duration(seconds) * time.Second),
			ServerTime:      now.Add(-time.Duration(seconds) * time.Second),
			Heads:           1,
			Sessions:        2,
			Interval:        10 * time.Second,
			BlockedSessions: 1,
		}, []Session{{ID: 51, Head: HeadSession, BlockedSessions: 1}}))
	}
	require.NoError(t, store.Finalize(t.Context()))
	sampled, err := recorder.Window(t.Context(), now.Add(-time.Minute), now)
	require.NoError(t, err)
	require.Empty(t, sampled.Unsampled)
	require.Len(t, sampled.expected, 6)

	journals, err := filepath.Glob(filepath.Join(recorder.Dir(), "*", journalName+"*.journal"))
	require.NoError(t, err)
	require.Len(t, journals, 1)
	file, err := os.OpenFile(journals[0], os.O_WRONLY, 0)
	require.NoError(t, err)
	_, err = file.WriteAt(make([]byte, 8), 0)
	require.NoError(t, err)
	require.NoError(t, file.Close())

	store = newTestStore(t, root)
	for range 2 {
		require.NoError(t, store.Maintain(t.Context()))
		streams, err := store.Streams()
		require.NoError(t, err)
		require.Len(t, streams, 1, "the damaged file still has to be deleted")
		assert.Equal(t, "Prod 1", streams[0].Job)
		window, err := streams[0].Window(t.Context(), now.Add(-time.Minute), now)
		require.NoError(t, err)
		assert.Empty(t, window.expected)
		assert.Equal(t, []Unsampled{{
			From: now.Add(-time.Minute),
			To:   now,
			Text: "Nothing is stored for this time",
		}}, window.Unsampled)
	}

	setAside, err := filepath.Glob(filepath.Join(recorder.Dir(), "*", "*"+filepath.Base(journals[0])+"*"))
	require.NoError(t, err)
	require.Len(t, setAside, 1)
	require.NoError(t, os.Remove(setAside[0]), "as the journal does some days later")
	require.NoError(t, store.Maintain(t.Context()))
	assert.False(t, store.Available())
	assert.NoDirExists(t, recorder.Dir())
}

func runTestStore(t testing.TB, store *Store) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		assert.NoError(t, store.Finalize(context.Background()))
	})
}

func newTestStore(t *testing.T, root string) *Store {
	t.Helper()
	store := NewStore(root, testHost(t))
	runTestStore(t, store)
	return store
}

func newTestRecorder(t *testing.T, store *Store, job string, policy eventjournal.Policy) *Recorder {
	t.Helper()
	recorder, err := store.Record(t.Context(), job, policy)
	require.NoError(t, err)
	return recorder
}

func testHost(t *testing.T) *eventjournal.HostIdentity {
	dir := t.TempDir()
	return eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: dir,
		}
	})
}

func collect[T any](t *testing.T, rows iter.Seq2[T, error]) []T {
	t.Helper()
	var out []T
	for value, err := range rows {
		require.NoError(t, err)
		out = append(out, value)
	}
	return out
}

func inUTC(samples []Sample) []Sample {
	for i := range samples {
		samples[i].Time = samples[i].Time.UTC()
	}
	return samples
}
