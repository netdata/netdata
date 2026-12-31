// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStream_Window(t *testing.T) {
	const (
		unknown = "Nothing is stored for this time"
		timeout = "Sample failed: timeout"
	)
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	// A sample every 10 seconds, the first one at from.
	samples := func(from, to int) []Sample {
		var out []Sample
		for s := from; s <= to; s += 10 {
			out = append(out, Sample{
				ID:       fmt.Sprintf("s%d", s),
				Source:   SourceAgent,
				Time:     at(s),
				Interval: 10*time.Second - time.Millisecond,
			})
		}
		return out
	}
	blocking := samples(10, 60)
	blocking[2].BlockedSessions = 2
	blocking[5].BlockedSessions = 1
	openGap := Gap{
		From:       at(60),
		To:         at(290),
		ServerFrom: at(60),
		ServerTo:   at(290),
		Result:     GapOpen,
	}
	reported := Sample{
		ID:              openGap.SampleIDPrefix() + "1",
		Source:          SourceReport,
		Time:            at(200),
		Interval:        10 * time.Second,
		BlockedSessions: 1,
	}
	closedGap := openGap
	closedGap.Result, closedGap.MinWait, closedGap.Samples = GapComplete, 40*time.Second, 1
	const deleted = "Some lock wait reports may be missing: some are no longer stored " +
		"(SQL Server reporting is best effort, estimated wait threshold 40s)"
	filledWithTwo, quiet := closedGap, closedGap
	filledWithTwo.Samples, quiet.Samples = 2, 0
	laterReport := reported
	laterReport.ID, laterReport.Time = openGap.SampleIDPrefix()+"2", at(250)
	overlapsEnd := Sample{
		ID:       "overlap",
		Source:   SourceAgent,
		Time:     at(120),
		Interval: time.Minute,
	}
	repeated := samples(15, 25) // after the clock was set back
	for i := range repeated {
		repeated[i].BlockedSessions = 1
	}

	tests := map[string]struct {
		samples  []Sample
		failures []Failure
		gaps     []Gap
		from, to int
		want     []string
		blocking []string
	}{
		"sampled all the time": {
			samples:  blocking,
			to:       60,
			blocking: []string{"s30 10", "s60 10"},
		},
		"the next sample is still to come": {
			samples: samples(10, 60),
			to:      84,
		},
		"a later sample covers the end of the window": {
			samples: append(append(samples(10, 60), samples(100, 110)...), overlapsEnd),
			to:      95,
		},
		"a later sample confirms a tail gap": {
			samples: append(samples(10, 60), samples(100, 110)...),
			to:      78,
			want:    []string{"60-78 " + unknown},
		},
		"samples outside of the window do not count": {
			samples:  blocking,
			from:     31,
			to:       55,
			blocking: nil,
		},
		"an empty history": {
			to:   60,
			want: []string{"0-60 " + unknown},
		},
		"before the first sample": {
			samples: samples(110, 200),
			to:      200,
			want:    []string{"0-100 " + unknown},
		},
		"a time without samples": {
			samples: append(samples(10, 60), samples(80, 120)...),
			to:      120,
			want:    []string{"60-70 " + unknown},
		},
		"sampling fails since before the window": {
			samples:  samples(10, 60),
			failures: []Failure{{Time: at(20), Reason: "permission"}, {Time: at(70), Reason: "timeout"}},
			from:     100,
			to:       200,
			want:     []string{"100-200 " + timeout},
		},
		"sampling never worked": {
			failures: []Failure{{Time: at(10), Reason: "timeout"}},
			from:     100,
			to:       200,
			want:     []string{"100-200 " + timeout},
		},
		"a window inside a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    100,
			to:      200,
			want:    []string{"100-200 " + openGap.Summary()},
		},
		"a short window inside a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    100,
			to:      104,
			want:    []string{"100-104 " + openGap.Summary()},
		},
		"a short window without samples": {
			samples: append(samples(10, 60), samples(80, 120)...),
			from:    62,
			to:      66,
			want:    []string{"62-66 " + unknown},
		},
		"a window that touches a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    30,
			to:      61,
		},
		"a point at the beginning of a gap": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{openGap},
			from:    60,
			to:      60,
			want:    []string{"60-60 " + openGap.Summary()},
		},
		"a clock set back": {
			samples:  append(samples(10, 60), repeated...),
			to:       60,
			blocking: []string{"s15 5", "s25 5"},
		},
		"a closed gap that lost a sample": {
			samples:  append(append(samples(10, 60), samples(300, 320)...), reported),
			gaps:     []Gap{openGap, filledWithTwo},
			from:     210,
			to:       320,
			want:     []string{"210-290 " + deleted},
			blocking: nil,
		},
		"a closed gap that lost all samples": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{closedGap},
			to:      320,
			want:    []string{"60-290 " + deleted},
		},
		"a closed gap without reports": {
			samples: append(samples(10, 60), samples(300, 320)...),
			gaps:    []Gap{quiet},
			to:      320,
			want: []string{
				"60-290 No lock wait reports found in the available files (SQL Server reporting is best effort, estimated wait threshold 40s)",
			},
		},
		"a closed gap with reports": {
			samples:  append(append(samples(10, 60), samples(300, 320)...), reported),
			gaps:     []Gap{openGap, closedGap},
			to:       400,
			want:     []string{"60-290 " + closedGap.Summary(), "320-400 " + unknown},
			blocking: []string{reported.ID + " 10"},
		},
		"late reports outside the window still count towards a gap total": {
			samples: append(append(samples(10, 60), samples(300, 320)...), reported, laterReport),
			gaps:    []Gap{openGap, filledWithTwo},
			from:    210,
			to:      230,
			want:    []string{"210-230 " + filledWithTwo.Summary()},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
			for _, sample := range test.samples {
				sample.ServerTime = sample.Time
				if sample.BlockedSessions > 0 {
					sample.Heads, sample.Sessions = 1, sample.BlockedSessions+1
				}
				require.NoError(t, recorder.AddSample(t.Context(), sample, nil))
			}
			for _, failure := range test.failures {
				require.NoError(t, recorder.AddFailure(t.Context(), failure))
			}
			for _, gap := range test.gaps {
				gap.Time = at(300)
				require.NoError(t, recorder.AddGap(t.Context(), gap))
			}
			require.NoError(t, recorder.Flush(t.Context()))

			window, err := recorder.Window(t.Context(), at(test.from), at(test.to))
			require.NoError(t, err)
			var got []string
			for _, u := range window.Unsampled {
				got = append(
					got,
					fmt.Sprintf("%.0f-%.0f %s", u.From.Sub(start).Seconds(), u.To.Sub(start).Seconds(), u.Text),
				)
			}
			assert.Equal(t, test.want, got)
			var ids []string
			for id, want := range window.expected {
				if want.duration > 0 {
					ids = append(ids, fmt.Sprintf("%s %.0f", id, want.duration.Seconds()))
				}
			}
			assert.ElementsMatch(t, test.blocking, ids)
		})
	}
}

// The limits delete the samples of a filled gap before the row that says what is known about it.
func TestStream_Window_AfterAgeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := NewStore(t.TempDir(), testHost(t))
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			store.Run(ctx)
		}()
		defer func() {
			cancel()
			<-stopped
			assert.NoError(t, store.Finalize(context.Background()))
		}()
		policy := DefaultPolicy()
		policy.MaxDuration = 24 * time.Hour
		recorder := newTestRecorder(t, store, "local", policy)

		start := time.Now()
		gap := Gap{
			Time:    start,
			From:    start.Add(-23 * time.Hour),
			To:      start,
			Result:  GapComplete,
			Samples: 22,
			MinWait: 20 * time.Second,
		}
		for hours := gap.Samples; hours > 0; hours-- {
			require.NoError(t, recorder.AddSample(t.Context(), Sample{
				ID:              fmt.Sprintf("%s%d", gap.SampleIDPrefix(), hours),
				Source:          SourceReport,
				Time:            start.Add(-time.Duration(hours) * time.Hour),
				ServerTime:      start.Add(-time.Duration(hours) * time.Hour),
				Interval:        10 * time.Second,
				Sessions:        1,
				Heads:           1,
				BlockedSessions: 1,
			}, []Session{{ID: 51, Head: HeadSession, BlockedSessions: 1}}))
		}
		require.NoError(t, recorder.AddGap(t.Context(), gap))
		require.NoError(t, recorder.Flush(t.Context()))
		before, err := recorder.Window(t.Context(), gap.From, gap.To)
		require.NoError(t, err)
		require.Len(t, before.Unsampled, 1)
		assert.Equal(t, gap.Summary(), before.Unsampled[0].Text)
		require.Len(t, before.expected, gap.Samples)

		// Between the marker and root scans, some files expire. Neither this request nor
		// the next one may still report that all the evidence is available.
		time.Sleep(12 * time.Hour)
		require.NoError(t, recorder.Flush(t.Context()))
		require.NoError(t, before.CheckHeads(t.Context(), &recorder.Stream, gap.From, nil))
		require.Greater(t, len(before.Unsampled), 1)
		assert.False(t, before.Unsampled[0].MissingHeads)
		assert.Contains(t, before.Unsampled[0].Text, "may be missing")
		for _, part := range before.Unsampled[1:] {
			assert.True(t, part.MissingHeads)
			assert.Equal(t, 10*time.Second, part.To.Sub(part.From), "the time of one report, not of the gap")
		}
		after, err := recorder.Window(t.Context(), gap.From, gap.To)
		require.NoError(t, err)
		require.Len(t, after.Unsampled, 1)
		require.Less(t, len(after.expected), gap.Samples)
		assert.Contains(t, after.Unsampled[0].Text, "may be missing")
	})
}

func TestStream_Window_Committed(t *testing.T) {
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	now := time.Now().Truncate(time.Second)
	gap := Gap{
		Time:    now,
		From:    now.Add(-80 * time.Second),
		To:      now.Add(-20 * time.Second),
		Result:  GapComplete,
		Samples: 2,
		MinWait: 20 * time.Second,
	}
	id := gap.SampleIDPrefix() + "1"
	for _, sample := range []Sample{
		{ID: "idle", Time: now.Add(-10 * time.Second), Source: SourceAgent},
		{ID: "next", Time: now, Source: SourceAgent},
		{ID: id, Time: now.Add(-30 * time.Second), Source: SourceReport, BlockedSessions: 1, Heads: 1},
		{ID: id, Time: now.Add(-30 * time.Second), Source: SourceReport, BlockedSessions: 1, Heads: 1},
	} {
		sample.Interval = 10 * time.Second
		sample.ServerTime = sample.Time
		require.NoError(t, recorder.AddSample(t.Context(), sample, nil))
	}
	require.NoError(t, recorder.AddGap(t.Context(), gap))
	require.NoError(t, recorder.Flush(t.Context()))
	w, err := recorder.Window(t.Context(), now.Add(-30*time.Second), now.Add(-10*time.Second))
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"idle": true, id: true}, w.Committed)
	require.Contains(t, w.expected, id, "the report is still visible in Logs")
	assert.Zero(t, w.expected[id].duration, "the report ends at the left boundary")
	require.Len(t, w.Unsampled, 1)
	assert.Contains(t, w.Unsampled[0].Text, "no longer stored", "a duplicate cannot replace a missing report")
}

// Only samples that stand for time in the window count. A sample without its marker is not in the history: the Agent
// stopped, or the write failed.
func TestWindow_CheckHeads_VisitsSamplesWithTime(t *testing.T) {
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	from := time.Now().Add(-time.Minute).Truncate(time.Second)
	add := func(session int, at time.Duration, marker bool) {
		sample := Sample{
			ID:              strconv.Itoa(session),
			Source:          SourceAgent,
			Time:            from.Add(at),
			ServerTime:      from.Add(at),
			Interval:        10 * time.Second,
			Sessions:        2,
			BlockedSessions: 1,
			Heads:           1,
		}
		head := Session{ID: session, Head: HeadSession, BlockedSessions: 1}
		if marker {
			require.NoError(t, recorder.AddSample(t.Context(), sample, []Session{head}))
		} else {
			require.NoError(t, recorder.add(t.Context(), &row{sample: &sample, session: &head}))
		}
	}
	add(51, -10*time.Second, true)
	add(52, 0, true)
	add(53, 3*time.Second, false)
	add(54, 5*time.Second, true)
	require.NoError(t, recorder.Flush(t.Context()))

	w, err := recorder.Window(t.Context(), from, from.Add(10*time.Second))
	require.NoError(t, err)
	got := make(map[int]time.Duration)
	require.NoError(t, w.CheckHeads(t.Context(), &recorder.Stream, from, func(row *StoredSession, duration time.Duration) {
		got[row.Session.ID] = duration
	}))
	assert.Equal(t, map[int]time.Duration{54: 5 * time.Second}, got)
	require.Len(t, w.Samples, 1)
	assert.Equal(t, from.Add(5*time.Second), w.Samples[0].To)
	assert.Equal(t, 5*time.Second, w.Samples[0].To.Sub(w.Samples[0].From))
	assert.Equal(t, map[string]bool{"52": true, "54": true}, w.Committed)
}

// A repeated report has one session per ID. Another copy of a root cannot fill
// the place of a different root whose journal file has expired.
func TestWindow_CheckHeads_RepeatedReport(t *testing.T) {
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	now := time.Now().Truncate(time.Second)
	gap := Gap{
		Time:    now,
		From:    now.Add(-time.Minute),
		To:      now,
		Result:  GapComplete,
		Samples: 1,
		MinWait: 20 * time.Second,
	}
	sample := Sample{
		ID:              gap.SampleIDPrefix() + "1",
		Source:          SourceReport,
		Time:            now.Add(-20 * time.Second),
		ServerTime:      now.Add(-20 * time.Second),
		Interval:        10 * time.Second,
		Sessions:        4,
		BlockedSessions: 2,
		Heads:           2,
		StoredSessions:  3,
	}
	for range 2 {
		require.NoError(
			t,
			recorder.AddSample(t.Context(), sample, []Session{{ID: 51, Head: HeadSession, BlockedSessions: 1}}),
		)
	}
	require.NoError(t, recorder.AddGap(t.Context(), gap))
	require.NoError(t, recorder.Flush(t.Context()))
	w, err := recorder.Window(t.Context(), gap.From, gap.To)
	require.NoError(t, err)
	var sessions []int
	require.NoError(
		t,
		w.CheckHeads(t.Context(), &recorder.Stream, gap.From, func(row *StoredSession, _ time.Duration) {
			sessions = append(sessions, row.Session.ID)
		}),
	)
	assert.Equal(t, []int{51}, sessions)
	require.Len(t, w.Unsampled, 2)
	assert.False(t, w.Unsampled[0].MissingHeads)
	assert.True(t, w.Unsampled[1].MissingHeads)
	assert.Equal(t, sample.Time, w.Unsampled[1].To.Local())
	assert.Equal(t, sample.Interval, w.Unsampled[1].To.Sub(w.Unsampled[1].From))
}

// A gap that already says why reports can be missing keeps its reason when some of its reports lack blockers.
func TestWindow_CheckHeads_KeepsReasonOfGap(t *testing.T) {
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	now := time.Now().Truncate(time.Second)
	gap := Gap{
		Time:    now,
		From:    now.Add(-time.Hour),
		To:      now,
		Result:  GapIncomplete,
		Reason:  "the event session has dropped events",
		Samples: 2,
		MinWait: 20 * time.Second,
	}
	for i, others := range []int{2, 0} { // a blocker was deleted, or is over the row limit
		at := gap.From.Add(time.Duration(i+1) * 20 * time.Minute)
		sample := Sample{
			ID:              gap.SampleIDPrefix() + strconv.Itoa(i),
			Source:          SourceReport,
			Time:            at,
			ServerTime:      at,
			Interval:        10 * time.Second,
			Sessions:        3,
			BlockedSessions: 1,
			Heads:           2,
			StoredSessions:  others, // AddSample adds the head
		}
		head := []Session{{ID: 51, Head: HeadSession, BlockedSessions: 1}}
		require.NoError(t, recorder.AddSample(t.Context(), sample, head))
	}
	require.NoError(t, recorder.AddGap(t.Context(), gap))
	require.NoError(t, recorder.Flush(t.Context()))
	w, err := recorder.Window(t.Context(), gap.From, gap.To)
	require.NoError(t, err)
	require.NoError(t, w.CheckHeads(t.Context(), &recorder.Stream, gap.From, nil))
	require.Len(t, w.Unsampled, 3)
	assert.Equal(t, gap.Summary(), w.Unsampled[0].Text)
	assert.False(t, w.Unsampled[0].MissingHeads)
	assert.NotEqual(t, w.Unsampled[1].Text, w.Unsampled[2].Text)
}

func TestWindow_CheckHeads_JoinsParts(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	at := func(seconds int) time.Time { return now.Add(time.Duration(seconds-100) * time.Second) }
	type stored struct {
		at, interval   int
		complete, idle bool
	}
	type part struct{ from, to int }
	tests := map[string]struct {
		samples []stored
		want    []part
	}{
		"one after another": {
			samples: []stored{{at: 10, interval: 10}, {at: 22, interval: 12}},
			want:    []part{{0, 22}},
		},
		"earlier versions left 5 seconds after a failed sample": {
			samples: []stored{{at: 10, interval: 10}, {at: 35, interval: 20}},
			want:    []part{{0, 35}},
		},
		"a complete sample between them": {
			samples: []stored{{at: 10, interval: 10}, {at: 18, interval: 8, complete: true}, {at: 28, interval: 10}},
			want:    []part{{0, 10}, {18, 28}},
		},
		// The first report of a gap stands only for the time since the gap started.
		"a short complete sample between them": {
			samples: []stored{{at: 10, interval: 10}, {at: 13, interval: 3, complete: true}, {at: 23, interval: 10}},
			want:    []part{{0, 10}, {13, 23}},
		},
		"a short sample without blocked sessions between them": {
			samples: []stored{{at: 10, interval: 10}, {at: 13, interval: 3, idle: true}, {at: 23, interval: 10}},
			want:    []part{{0, 10}, {13, 23}},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
			for _, s := range test.samples {
				sample := Sample{
					ID:              fmt.Sprintf("s%d", s.at),
					Source:          SourceAgent,
					Time:            at(s.at),
					ServerTime:      at(s.at),
					Interval:        time.Duration(s.interval) * time.Second,
					Sessions:        3,
					BlockedSessions: 1,
					Heads:           2,
				}
				head := []Session{{ID: 51, Head: HeadSession, BlockedSessions: 1}}
				if s.complete {
					sample.Heads = 1
				}
				if s.idle {
					sample.Sessions, sample.BlockedSessions, sample.Heads, head = 0, 0, 0, nil
				}
				require.NoError(t, recorder.AddSample(t.Context(), sample, head))
			}
			require.NoError(t, recorder.Flush(t.Context()))
			last := test.samples[len(test.samples)-1].at
			w, err := recorder.Window(t.Context(), at(0), at(last))
			require.NoError(t, err)
			require.NoError(t, w.CheckHeads(t.Context(), &recorder.Stream, at(0), nil))
			var got []part
			for _, u := range w.Unsampled {
				assert.True(t, u.MissingHeads)
				got = append(got, part{int(u.From.Sub(at(0)).Seconds()), int(u.To.Sub(at(0)).Seconds())})
			}
			assert.Equal(t, test.want, got)
		})
	}
}
