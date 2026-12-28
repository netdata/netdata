// SPDX-License-Identifier: GPL-3.0-or-later

package sessionhistory

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/waitcategory"
)

func TestStream_SampledTime(t *testing.T) {
	const unknown = "Nothing is stored for this time"
	start := time.Now().Add(-6 * time.Hour).Truncate(time.Second)
	at := func(seconds int) time.Time { return start.Add(time.Duration(seconds) * time.Second) }
	sample := func(id string, second, interval int) Sample {
		return Sample{
			ID:       id,
			Source:   SourceAgent,
			Time:     at(second),
			Interval: time.Duration(interval) * time.Second,
		}
	}
	// A sample every 10 seconds. The first one stands for the 10 seconds after from.
	samples := func(from, to int) []Sample {
		var out []Sample
		for s := from + 10; s <= to; s += 10 {
			out = append(out, sample(fmt.Sprintf("s%d", s), s, 10))
		}
		return out
	}
	join := func(parts ...[]Sample) (all []Sample) {
		for _, part := range parts {
			all = append(all, part...)
		}
		return all
	}
	report := sample("report", 45, 10)
	report.Source = SourceReport
	filled := Gap{
		From:    at(20),
		To:      at(70),
		Result:  GapComplete,
		Samples: 1,
		MinWait: 20 * time.Second,
	}
	quiet := filled
	quiet.Samples = 0

	tests := map[string]struct {
		samples  []Sample // in the order in which they were written
		failures []Failure
		gaps     []Gap
		from, to int
		want     []string
		holes    []string
	}{
		"the time frame starts and ends inside a sample": {
			samples: samples(0, 60),
			from:    14,
			to:      33,
			want:    []string{"s20 14-20", "s30 20-30", "s40 30-33"},
		},
		"the time frame lies inside a sample": {
			samples: samples(0, 60),
			from:    12,
			to:      18,
			want:    []string{"s20 12-18"},
		},
		"samples that overlap": {
			samples: []Sample{sample("a", 10, 10), sample("b", 20, 14), sample("c", 30, 10)},
			to:      30,
			want:    []string{"a 0-10", "b 10-20", "c 20-30"},
		},
		"the next sample is still to come": {
			samples: samples(0, 20),
			to:      40,
			want:    []string{"s10 0-10", "s20 10-20"},
		},
		"a time without samples": {
			samples:  join(samples(0, 20), samples(60, 80)),
			failures: []Failure{{Time: at(30), Reason: "timeout"}},
			to:       80,
			want:     []string{"s10 0-10", "s20 10-20", "s70 60-70", "s80 70-80"},
			holes:    []string{"20-60 Sample failed: timeout"},
		},
		"samples from reports do not count": {
			samples: join(samples(0, 20), samples(60, 80), []Sample{report}),
			gaps:    []Gap{filled},
			to:      80,
			want:    []string{"s10 0-10", "s20 10-20", "s70 60-70", "s80 70-80"},
			holes:   []string{"20-60 The sessions were not sampled (reported)"},
		},
		"a gap without reports": {
			samples: join(samples(0, 20), samples(60, 80)),
			gaps:    []Gap{quiet},
			to:      80,
			want:    []string{"s10 0-10", "s20 10-20", "s70 60-70", "s80 70-80"},
			holes:   []string{"20-60 " + unknown},
		},
		"a clock set back": {
			samples: []Sample{sample("a", 10, 10), sample("b", 20, 10), sample("c", 15, 10), sample("d", 25, 10)},
			to:      25,
			want:    []string{"a 0-10", "c 10-15", "b 15-20", "d 20-25"},
		},
		"the clock was two hours ahead": {
			samples: join(samples(0, 10), []Sample{sample("ahead", 7200, 10)}, samples(10, 40)),
			to:      40,
			want:    []string{"s10 0-10", "s20 10-20", "s30 20-30", "s40 30-40"},
		},
		"the clock was a minute ahead, and the time frame ends in that minute": {
			samples: join(samples(0, 20), []Sample{sample("ahead1", 90, 10), sample("ahead2", 100, 10), sample("ahead3", 110, 10)},
				samples(50, 120)),
			from:  0,
			to:    95,
			want:  []string{"s10 0-10", "s20 10-20", "s60 50-60", "s70 60-70", "s80 70-80", "ahead1 80-90", "ahead2 90-95"},
			holes: []string{"20-50 " + unknown},
		},
		"the same sample twice": {
			samples: join(samples(0, 20), samples(10, 20)),
			to:      20,
			want:    []string{"s10 0-10", "s20 10-20"},
		},
		"no samples": {
			samples: samples(0, 20),
			from:    100,
			to:      200,
			holes:   []string{"100-200 " + unknown},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
			for _, sample := range test.samples {
				sample.ServerTime = sample.Time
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

			sampled, err := recorder.SampledTime(t.Context(), at(test.from), at(test.to))
			require.NoError(t, err)
			var got, holes []string
			for i, part := range sampled.Samples {
				got = append(
					got,
					fmt.Sprintf("%s %.0f-%.0f", part.id, part.From.Sub(start).Seconds(), part.To.Sub(start).Seconds()),
				)
				assert.Equal(t, i, sampled.index[part.id])
			}
			for _, u := range sampled.Unsampled {
				hole := fmt.Sprintf("%.0f-%.0f %s", u.From.Sub(start).Seconds(), u.To.Sub(start).Seconds(), u.Text)
				if u.Reported {
					hole += " (reported)"
				}
				holes = append(holes, hole)
			}
			assert.Equal(t, test.want, got)
			assert.Len(t, sampled.index, len(test.want))
			assert.Equal(t, test.holes, holes)
		})
	}
}

func TestSampledTime_ReadRequests(t *testing.T) {
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	add := func(second int, source string, sessions ...Session) {
		t.Helper()
		at := start.Add(time.Duration(second) * time.Second)
		require.NoError(t, recorder.AddSample(t.Context(), Sample{
			ID:         fmt.Sprintf("%s-%d", source, second),
			Source:     source,
			Time:       at,
			ServerTime: at,
			Interval:   10 * time.Second,
			Sessions:   len(sessions) + 1, // one is over the row limit
		}, sessions))
	}
	running := func(s Session) Session {
		s.ID, s.Role, s.Request = 51, RoleRunning, &Request{}
		s.Database, s.QueryHash = "Shop", "0x01"
		return s
	}
	add(10, SourceAgent, running(Session{
		Application: "before the time frame",
	}))
	add(
		20,
		SourceAgent,
		running(Session{
			Application: "Checkout",
			Host:        "web-1",
			Login:       "shop",
			WaitType:    "LCK_M_S",
			Command:     "SELECT",
			Root: &Root{
				Session:     63,
				Application: "Management Studio",
			},
		}),
		Session{
			ID:              63,
			Role:            RoleRootBlocker,
			Head:            HeadSession,
			BlockedSessions: 1,
			QueryHash:       "0x02",
		}, // idle
		running(Session{
			Application: "no wait",
		}),
		running(Session{
			Application: "waits for time",
			WaitType:    "WAITFOR",
		}),
		running(Session{
			Application:    "parallel, workers read",
			WaitType:       "CXPACKET",
			WorkerActivity: "PAGEIOLATCH_SH",
		}),
		running(Session{
			Application:    "parallel, workers run",
			WaitType:       "CXPACKET",
			WorkerActivity: waitcategory.CPU,
		}),
		running(Session{
			Application: "parallel, old row",
			WaitType:    "CXPACKET",
		}),
		running(
			Session{
				Application:    "blocked, workers wait for each other",
				WaitType:       "LCK_M_S",
				WorkerActivity: "CXCONSUMER",
			},
		),
	)
	add(25, SourceReport, running(Session{
		Application: "report",
	}))
	backup := running(Session{
		Application: "backup",
		Command:     "BACKUP DATABASE",
		WaitType:    "BACKUPIO",
	})
	backup.QueryHash = ""
	add(30, SourceAgent, backup)
	add(50, SourceAgent, running(Session{
		Application: "after the time frame",
	}))
	require.NoError(t, recorder.Flush(t.Context()))

	sampled, err := recorder.SampledTime(t.Context(), start.Add(10*time.Second), start.Add(35*time.Second))
	require.NoError(t, err)
	require.Len(t, sampled.Samples, 2)
	var got []ActiveRequest
	require.NoError(t, sampled.ReadRequests(t.Context(), func(r *ActiveRequest) { got = append(got, *r) }))

	shop := QueryID{
		Database: "Shop",
		Hash:     "0x01",
	}
	want := []ActiveRequest{
		{
			Query:       shop,
			Activity:    waitcategory.ActivityLock,
			WaitType:    "LCK_M_S",
			Application: "Checkout",
			Host:        "web-1",
			Login:       "shop",
			Root: BlockingRoot{
				Session:     "63",
				Application: "Management Studio",
			},
		},
		{Query: shop, Activity: waitcategory.ActivityCPU, WaitType: "CPU", Application: "no wait"},
		{
			Query:       shop,
			Activity:    waitcategory.ActivityBufferIO,
			WaitType:    "PAGEIOLATCH_SH",
			Application: "parallel, workers read",
		},
		{Query: shop, Activity: waitcategory.ActivityCPU, WaitType: "CPU", Application: "parallel, workers run"},
		{
			Query:       shop,
			Activity:    waitcategory.ActivityParallelism,
			WaitType:    "CXPACKET",
			Application: "parallel, old row",
		},
		{
			Query:       shop,
			Activity:    waitcategory.ActivityLock,
			WaitType:    "LCK_M_S",
			Application: "blocked, workers wait for each other",
		},
		{
			Sample: 1,
			Query: QueryID{
				Database: "Shop",
				Command:  "BACKUP DATABASE",
			},
			Activity:    waitcategory.ActivityOtherDiskIO,
			WaitType:    "BACKUPIO",
			Application: "backup",
		},
	}
	assert.Equal(t, want, got)
	assert.Equal(t, 8, sampled.Samples[0].Found, "also the rows that do not count as active")
	assert.Equal(t, 9, sampled.Samples[0].Sessions)
	assert.Equal(t, 1, sampled.Samples[1].Found)
	assert.True(t, sampled.CommandHasHash(QueryID{
		Database: "Shop",
		Command:  "SELECT",
	}))
	assert.False(t, sampled.CommandHasHash(want[6].Query))
}

func TestSampledTime_QueryTexts(t *testing.T) {
	start := time.Now().Add(-time.Hour).Truncate(time.Second)
	recorder := newTestRecorder(t, newTestStore(t, t.TempDir()), "local", DefaultPolicy())
	query := func(database, hash string) QueryID {
		return QueryID{
			Database: database,
			Hash:     hash,
		}
	}
	for i := 1; i <= 3; i++ {
		var sessions []Session
		for _, q := range []QueryID{query("Shop", "0x01"), query("Test", "0x01"), query("Shop", "0x02")} {
			sessions = append(sessions, Session{
				ID:        51,
				Role:      RoleRunning,
				Request:   &Request{},
				Database:  q.Database,
				QueryHash: q.Hash,
				Query:     fmt.Sprintf("%s %s %d", q.Database, q.Hash, i),
			})
		}
		at := start.Add(time.Duration(i) * 10 * time.Second)
		require.NoError(t, recorder.AddSample(t.Context(), Sample{
			ID:         fmt.Sprint(i),
			Source:     SourceAgent,
			Time:       at,
			ServerTime: at,
			Interval:   10 * time.Second,
			Sessions:   len(sessions),
		}, sessions))
	}
	require.NoError(t, recorder.Flush(t.Context()))
	sampled, err := recorder.SampledTime(t.Context(), start, start.Add(30*time.Second))
	require.NoError(t, err)

	texts, err := sampled.QueryTexts(t.Context(), map[QueryID]int{
		query("Shop", "0x01"): 2,
		query("Test", "0x01"): 2,
		query("Shop", "0x03"): 2, // no longer stored
	})
	require.NoError(t, err)
	assert.Equal(t, map[QueryID]string{
		query("Shop", "0x01"): "Shop 0x01 3",
		query("Test", "0x01"): "Test 0x01 3",
	}, texts)

	texts, err = sampled.QueryTexts(t.Context(), nil)
	require.NoError(t, err)
	assert.Empty(t, texts)
}
