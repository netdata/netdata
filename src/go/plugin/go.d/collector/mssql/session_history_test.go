// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/eventjournal"
)

func TestSessionRecorder(t *testing.T) {
	const maxAge = 30 * 24 * time.Hour
	good := func(server string) func(context.Context) (string, error) {
		return func(context.Context) (string, error) { return server, nil }
	}
	failed := func(context.Context) (string, error) { return "", errors.New("dial tcp") }
	hung := func(ctx context.Context) (string, error) { <-ctx.Done(); return "", ctx.Err() }
	repeat := func(n int, read func(context.Context) (string, error)) []func(context.Context) (string, error) {
		return slices.Repeat([]func(context.Context) (string, error){read}, n)
	}

	type run struct {
		after time.Duration // since the end of the previous run
		reads []func(context.Context) (string, error)
	}
	tests := map[string]struct {
		runs []run
		// want has the stored rows without the gap at the start of the stream. Times are seconds since the first sample.
		want []string
	}{
		"regular samples": {
			runs: []run{{reads: repeat(3, good("a"))}},
			want: []string{"sample 0 for 10", "sample 10 for 10", "sample 20 for 10"},
		},
		"one missed sample": {
			runs: []run{{reads: slices.Concat(repeat(1, good("a")), repeat(1, hung), repeat(1, good("a")))}},
			want: []string{"sample 0 for 10", "failed 10: SQL Server did not answer in time", "sample 20 for 20"},
		},
		"an outage": {
			runs: []run{{reads: slices.Concat(repeat(1, good("a")), repeat(2, failed), repeat(2, hung), repeat(1, failed), repeat(2, good("a")))}},
			want: []string{
				"sample 0 for 10",
				"failed 10: the connection to SQL Server failed",
				"failed 30: SQL Server did not answer in time",
				"failed 50: the connection to SQL Server failed",
				"gap 0-50 open",
				"sample 60 for 10",
				"sample 70 for 10",
			},
		},
		"a panic": {
			runs: []run{{reads: slices.Concat(
				repeat(1, good("a")),
				repeat(1, func(context.Context) (string, error) { panic("bug") }),
				repeat(1, good("a")),
			)}},
			want: []string{"sample 0 for 10", "sample 20 for 20"},
		},
		"a quick reload": {
			runs: []run{{reads: repeat(2, good("a"))}, {after: 5 * time.Second, reads: repeat(2, good("a"))}},
			want: []string{"sample 0 for 10", "sample 10 for 10", "sample 15 for 5", "sample 25 for 10"},
		},
		"a job that was off": {
			runs: []run{{reads: repeat(2, good("a"))}, {after: time.Hour, reads: repeat(2, good("a"))}},
			want: []string{
				"sample 0 for 10",
				"sample 10 for 10",
				"gap 10-3600 open",
				"sample 3610 for 10",
				"sample 3620 for 10",
			},
		},
		"another server behind the address": {
			runs: []run{{reads: repeat(1, good("a"))}, {after: time.Hour, reads: repeat(1, good("b"))}},
			want: []string{
				"sample 0 for 10",
				"gap 0-3590 not filled: the job reached another server before",
				"sample 3600 for 10",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := runSessionHistory(t)
				policy := sessionhistory.DefaultPolicy()
				start := time.Now()
				for _, run := range test.runs {
					time.Sleep(run.after)
					stream, err := store.Record(t.Context(), "local", policy)
					require.NoError(t, err)
					ctx, cancel := context.WithCancel(t.Context())
					sampler := &scriptedSampler{
						reads: run.reads,
						done:  cancel,
					}
					recorder := &sessionRecorder{
						Logger:  logger.New(),
						sampler: sampler,
						stream:  stream,
						maxAge:  maxAge,
					}
					recorder.run(ctx)
					stream.Release()
				}

				streams, err := store.Streams()
				require.NoError(t, err)
				require.Len(t, streams, 1)
				require.NoError(t, streams[0].Flush(t.Context()))
				got := storedRows(t, streams[0], start)
				assert.Contains(t, got, fmt.Sprintf("gap -%.0f--10 open", maxAge.Seconds()), "the time before the first sample")
				got = slices.DeleteFunc(got, func(row string) bool { return row[:5] == "gap -" })
				assert.Equal(t, test.want, got)
			})
		})
	}
}

func TestCollector_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := runSessionHistory(t)
		c := New()
		c.sessionHistory = store
		require.NoError(t, c.Init(t.Context()))
		defer c.Cleanup(context.Background())

		ctx, cancel := context.WithCancel(t.Context())
		ready, returned := false, false
		go func() {
			assert.NoError(t, c.Run(ctx, func() { ready = true }))
			returned = true
		}()
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.True(t, ready)
		assert.False(t, returned, "the job would fail")
		assert.False(t, store.Available(), "the history is off by default and stores nothing")
		cancel()
		synctest.Wait()
		assert.True(t, returned)
	})
}

// runSessionHistory starts a store as the process does.
func runSessionHistory(t *testing.T) *SessionHistory {
	t.Helper()
	state := t.TempDir()
	store := sessionhistory.NewStore(t.TempDir(), eventjournal.NewHostIdentity(func() eventjournal.HostConfig {
		return eventjournal.HostConfig{
			StateDir: state,
		}
	}))
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		store.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
		assert.NoError(t, store.Finalize(context.Background()))
	})
	return store
}

// scriptedSampler answers with the name of the server or an error, and ends the run at the last read.
type scriptedSampler struct {
	reads []func(context.Context) (string, error)
	done  context.CancelFunc
}

func (s *scriptedSampler) Read(ctx context.Context) (sessionhistory.Sample, []sessionhistory.Session, error) {
	read := s.reads[0]
	s.reads = s.reads[1:]
	if len(s.reads) == 0 {
		// After this sample is stored and before the next one.
		time.AfterFunc(time.Millisecond, s.done)
	}
	server, err := read(ctx)
	return sessionhistory.Sample{
		Source: sessionhistory.SourceAgent,
		Server: sessionhistory.Server{
			Name: server,
		},
		ServerTime: time.Now().Add(-3 * time.Hour),
	}, nil, err
}

// storedRows lists the rows of a stream in order of time.
func storedRows(t *testing.T, stream *sessionhistory.Stream, start time.Time) []string {
	t.Helper()
	type row struct {
		at   time.Time
		text string
	}
	var rows []row
	seconds := func(at time.Time) string { return fmt.Sprintf("%.0f", at.Sub(start).Seconds()) }
	for s, err := range stream.Samples(t.Context(), time.Time{}) {
		require.NoError(t, err)
		rows = append(rows, row{s.Time, fmt.Sprintf("sample %s for %.0f", seconds(s.Time), s.Interval.Seconds())})
	}
	for f, err := range stream.Failures(t.Context(), time.Time{}) {
		require.NoError(t, err)
		rows = append(rows, row{f.Time, fmt.Sprintf("failed %s: %s", seconds(f.Time), f.Reason)})
	}
	for g, err := range stream.Gaps(t.Context(), time.Time{}) {
		require.NoError(t, err)
		text := fmt.Sprintf("gap %s-%s %s", seconds(g.From), seconds(g.To), g.Result)
		if g.Reason != "" {
			text += ": " + g.Reason
		}
		rows = append(rows, row{g.To, text})
	}
	slices.SortStableFunc(rows, func(a, b row) int { return a.at.Compare(b.at) })
	texts := make([]string, len(rows))
	for i := range rows {
		texts[i] = rows[i].text
	}
	return texts
}
