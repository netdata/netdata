// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	mssqlDriver "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/internal/sessionhistory/sessionhistorytest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc"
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
		distance time.Duration // between samples, sampleEvery when it is not set
		runs     []run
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
		"one missed sample at the longest distances": {
			distance: sampleEvery + maxSampleShift,
			runs:     []run{{reads: slices.Concat(repeat(1, good("a")), repeat(1, hung), repeat(1, good("a")))}},
			want:     []string{"sample 0 for 10", "failed 12: SQL Server did not answer in time", "sample 24 for 24"},
		},
		"an outage": {
			runs: []run{{reads: slices.Concat(
				repeat(1, good("a")),
				repeat(2, failed),
				repeat(2, hung),
				repeat(1, failed),
				repeat(2, good("a")),
			)}},
			want: []string{
				"sample 0 for 10",
				"failed 10: the connection to SQL Server failed",
				"failed 30: SQL Server did not answer in time",
				"failed 50: the connection to SQL Server failed",
				"gap 0-60 open",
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
				"gap 10-3610 open",
				"sample 3610 for 10",
				"sample 3620 for 10",
			},
		},
		"another server behind the address": {
			runs: []run{{reads: repeat(1, good("a"))}, {after: time.Hour, reads: repeat(1, good("b"))}},
			want: []string{
				"sample 0 for 10",
				"gap 0-3600 not filled: the job reached another server before",
				"sample 3600 for 10",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := sessionhistorytest.Run(t)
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
						Logger:   logger.New(),
						sampler:  sampler,
						distance: exactly(cmp.Or(test.distance, sampleEvery)),
						stream:   stream,
						maxAge:   maxAge,
						fill: func(ctx context.Context, _ []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
							<-ctx.Done()
							return nil, ctx.Err()
						},
					}
					recorder.run(ctx)
					stream.Release(t.Context())
				}

				streams, err := store.Streams()
				require.NoError(t, err)
				require.Len(t, streams, 1)
				require.NoError(t, streams[0].Flush(t.Context()))
				got := storedRows(t, streams[0], start)
				assert.Contains(
					t,
					got,
					fmt.Sprintf("gap -%.0f-0 open", maxAge.Seconds()),
					"the time before the first sample",
				)
				got = slices.DeleteFunc(got, func(row string) bool { return row[:5] == "gap -" })
				assert.Equal(t, test.want, got)
			})
		})
	}
}

// A short job that starts every minute counts as often as it runs. At exact distances its total would be zero or twice
// too high, however long the history is.
func TestSessionRecorder_SampleDistance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := &sampleList{
			Recorder: recordHistory(t),
		}
		recorder := &sessionRecorder{
			Logger:   logger.New(),
			sampler:  sampleIdleServer(nil),
			distance: sampleDistance,
			stream:   stream,
			maxAge:   time.Hour,
			fill: func(ctx context.Context, _ []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		const minutes, jobTakes = 120, 5 * time.Second
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), minutes*time.Minute)
		defer cancel()
		recorder.run(ctx)
		synctest.Wait()
		require.NotEmpty(t, stream.samples)

		var recorded, job time.Duration
		last, samples := start, stream.samples[1:] // the first one starts the history
		for _, sample := range samples {
			distance := sample.Time.Sub(last)
			last = sample.Time
			assert.InDelta(t, sampleEvery, distance, float64(maxSampleShift+time.Millisecond))
			assert.InDelta(t, distance, sample.Interval, float64(time.Millisecond), "the time that it stands for")
			recorded += sample.Interval
			// Samples every 10 seconds from the start would never meet it.
			if at := sample.Time.Sub(start.Add(3*time.Second)) % time.Minute; at < jobTakes {
				job += sample.Interval
			}
		}
		assert.InDelta(t, last.Sub(start), recorded, float64(len(samples))*float64(time.Millisecond), "no time is lost")
		// The limits are more than six standard deviations away, so chance does not fail the test.
		assert.InDelta(
			t,
			sampleEvery,
			recorded/time.Duration(len(samples)),
			float64(300*time.Millisecond),
			"on average",
		)
		assert.InDelta(t, minutes*jobTakes, job, float64(400*time.Second), "total time of the job")
	})
}

// The next sample can still be on its way, also when the last one failed.
func TestSessionRecorder_WindowUntilNow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := recordHistory(t)
		reads := 0
		sampler := sampleIdleServer(func() error {
			reads++
			switch reads {
			case 4:
				return errors.New("dial tcp")
			case 5:
				time.Sleep(sampleTimeout - time.Millisecond)
			}
			return nil
		})
		recorder := &sessionRecorder{
			Logger:   logger.New(),
			sampler:  sampler,
			distance: exactly(sampleEvery + maxSampleShift),
			stream:   stream,
			maxAge:   time.Hour,
			fill: func(ctx context.Context, _ []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go recorder.run(ctx)
		last := 2 * (sampleEvery + maxSampleShift) // before the one that fails
		for _, at := range []time.Duration{
			last + maxSampleInterval + sampleTimeout - 2*time.Millisecond, // the next one is about to come
			last + maxSampleInterval + sampleTimeout,
		} {
			time.Sleep(at - time.Since(start))
			window, err := stream.Window(t.Context(), start, time.Now())
			require.NoError(t, err)
			assert.Empty(t, window.Unsampled, at)
		}
		assert.Equal(t, 5, reads)
		cancel()
		synctest.Wait()
	})
}

func TestSessionRecorder_FillsGaps(t *testing.T) {
	// The samples and the reports find the same blocker.
	login := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	blocker := sessionhistory.Session{
		ID:              51,
		Role:            sessionhistory.RoleRootBlocker,
		Head:            sessionhistory.HeadSession,
		RootBlocker:     sessionhistory.RootBlockerSelf,
		TransactionID:   7,
		BlockedSessions: 1,
	}
	sampledBlocker := blocker
	sampledBlocker.LoginTime = login
	type fill = func(context.Context, []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error)
	reports := func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
		fills := make([]mssqlfunc.GapFill, len(gaps))
		for i, gap := range gaps {
			at := gap.To.Add(-100 * time.Second)
			fills[i].Gap = gap.Gap
			fills[i].Result, fills[i].Gap.Samples = sessionhistory.GapComplete, 1
			fills[i].Samples = []mssqlfunc.ReportSample{{
				Sample: sessionhistory.Sample{
					ID:         strconv.FormatInt(at.UnixMicro(), 36),
					Source:     sessionhistory.SourceReport,
					Time:       at,
					ServerTime: at,
					Interval:   7 * time.Second,
					Server:     gap.Server,
				},
				Sessions: []sessionhistory.Session{
					blocker,
				},
			}}
		}
		return fills, nil
	}
	onlyFirst := func(ctx context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
		return reports(ctx, gaps[:1])
	}
	after := func(d time.Duration, f fill) fill {
		return func(ctx context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(d):
				return f(ctx, gaps)
			}
		}
	}
	failed := func(context.Context, []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
		return nil, mssqlDriver.Error{
			Number:  25718,
			Message: "secret",
		}
	}
	panics := func(context.Context, []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) { panic("bug") }

	// Two gaps are open: 900 seconds an hour ago, and the hour since then.
	tests := map[string]struct {
		fills     []fill
		offlineAt time.Duration // the server stops to answer, for ten minutes
		runFor    time.Duration
		want      []string
		wantAt    []time.Duration // when each fill began
	}{
		"all gaps in one read": {
			fills:  []fill{after(35*time.Second, reports)},
			runFor: time.Minute,
			want: []string{
				"sample -3700 for 7", "gap -4500--3600 complete",
				"sample -100 for 7", "gap -3600-0 complete",
			},
			wantAt: []time.Duration{0},
		},
		"a read that stops after the first gap": {
			fills:  []fill{onlyFirst, reports},
			runFor: time.Minute,
			want: []string{
				"sample -3700 for 7", "gap -4500--3600 complete",
				"sample -100 for 7", "gap -3600-0 complete",
			},
			wantAt: []time.Duration{0, 0},
		},
		"a job that stops during the read": {
			fills:  []fill{after(time.Hour, reports)},
			runFor: time.Minute,
			wantAt: []time.Duration{0},
		},
		"reads that fail": {
			fills:  []fill{failed, panics, reports},
			runFor: 10 * time.Minute,
			want: []string{
				"sample -3700 for 7", "gap -4500--3600 complete",
				"sample -100 for 7", "gap -3600-0 complete",
			},
			wantAt: []time.Duration{0, time.Minute, 6 * time.Minute},
		},
		"reads that never work": {
			fills:  []fill{failed, failed, failed, failed},
			runFor: time.Hour,
			want: []string{
				"gap -4500--3600 not filled: the blocked process reports could not be read: SQL Server returned an error",
				"gap -3600-0 not filled: the blocked process reports could not be read: SQL Server returned an error",
			},
			wantAt: []time.Duration{0, time.Minute, 6 * time.Minute, 21 * time.Minute},
		},
		"an outage before the next try": {
			fills:     []fill{failed, reports},
			offlineAt: 30 * time.Second,
			runFor:    15 * time.Minute,
			want: []string{
				"sample -3700 for 7", "gap -4500--3600 complete",
				"sample -100 for 7", "gap -3600-0 complete",
				"sample 530 for 7", "gap 20-630 complete",
			},
			wantAt: []time.Duration{0, 630 * time.Second},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := recordHistory(t)
				start := time.Now()
				server := sessionhistory.Server{
					Name: "a",
				}
				ago := func(seconds int) time.Time { return start.Add(-time.Duration(seconds) * time.Second) }
				require.NoError(t, stream.AddGap(t.Context(), sessionhistory.Gap{
					Time:       ago(3600),
					From:       ago(4500),
					To:         ago(3600),
					ServerFrom: ago(4500),
					ServerTo:   ago(3600),
					Server:     server,
					Result:     sessionhistory.GapOpen,
				}))
				require.NoError(t, stream.AddSample(t.Context(), sessionhistory.Sample{
					ID:         "last",
					Source:     sessionhistory.SourceAgent,
					Time:       ago(3600),
					Interval:   sampleEvery,
					Server:     server,
					ServerTime: ago(3600),
				}, []sessionhistory.Session{sampledBlocker}))
				require.NoError(t, stream.Flush(t.Context()))

				var began []time.Duration
				recorder := &sessionRecorder{
					Logger: logger.New(),
					sampler: samplerFunc(
						func(context.Context) (sessionhistory.Sample, []sessionhistory.Session, error) {
							now := time.Since(start)
							if test.offlineAt > 0 && now >= test.offlineAt && now < test.offlineAt+10*time.Minute {
								return sessionhistory.Sample{}, nil, errors.New("dial tcp")
							}
							return sessionhistory.Sample{
								Source:     sessionhistory.SourceAgent,
								Server:     server,
								ServerTime: time.Now(),
							}, nil, nil
						},
					),
					distance: exactly(sampleEvery),
					stream:   stream,
					maxAge:   30 * 24 * time.Hour,
					fill: func(ctx context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
						began = append(began, time.Since(start))
						next := test.fills[0]
						test.fills = test.fills[1:]
						return next(ctx, gaps)
					},
				}
				ctx, cancel := context.WithTimeout(t.Context(), test.runFor)
				defer cancel()
				recorder.run(ctx)
				synctest.Wait() // a canceled read can finish after the job returns

				got := storedRows(t, &stream.Stream, start)
				got = slices.DeleteFunc(got, func(row string) bool {
					return !strings.HasPrefix(row, "gap") && !strings.HasSuffix(row, "for 7") ||
						strings.HasSuffix(row, "open")
				})
				if test.want == nil {
					assert.Empty(t, got)
				} else {
					assert.Equal(t, test.want, got)
				}
				assert.Equal(t, test.wantAt, began)
				for top, err := range stream.Heads(t.Context(), ago(4500)) {
					require.NoError(t, err)
					assert.Equal(t, sampledBlocker.BlockerID(), top.BlockerID())
				}
				open, err := stream.OpenGaps(t.Context(), time.Time{})
				require.NoError(t, err)
				assert.Len(t, open, map[bool]int{true: 2}[test.want == nil])
			})
		})
	}
}

// sampleList keeps the samples in memory, because a test with hundreds of them would take seconds to store them.
type sampleList struct {
	*sessionhistory.Recorder
	samples []sessionhistory.Sample
}

func (l *sampleList) AddSample(_ context.Context, sample sessionhistory.Sample, _ []sessionhistory.Session) error {
	l.samples = append(l.samples, sample)
	return nil
}

// brokenStream is a history that cannot be written for some time.
type brokenStream struct {
	*sessionhistory.Recorder
	broken     func() bool
	beforeOpen func() bool
	// failAfterFlush tells when Flush reports an error although the rows are on disk.
	failAfterFlush func() bool
}

func (s *brokenStream) Open(ctx context.Context) (bool, error) {
	replaced := s.beforeOpen != nil && s.beforeOpen()
	reopened, err := s.Recorder.Open(ctx)
	return reopened || replaced, err
}

func (s *brokenStream) write(add func() error) error {
	if s.broken() {
		return errors.New("no space left on device")
	}
	return add()
}

func (s *brokenStream) AddSample(
	ctx context.Context,
	sample sessionhistory.Sample,
	sessions []sessionhistory.Session,
) error {
	return s.write(func() error { return s.Recorder.AddSample(ctx, sample, sessions) })
}

func (s *brokenStream) AddFailure(ctx context.Context, failure sessionhistory.Failure) error {
	return s.write(func() error { return s.Recorder.AddFailure(ctx, failure) })
}

func (s *brokenStream) AddGap(ctx context.Context, gap sessionhistory.Gap) error {
	return s.write(func() error { return s.Recorder.AddGap(ctx, gap) })
}

func (s *brokenStream) Flush(ctx context.Context) error {
	return s.write(func() error {
		err := s.Recorder.Flush(ctx)
		if err == nil && s.failAfterFlush != nil && s.failAfterFlush() {
			err = errors.New("no space left on device")
		}
		return err
	})
}

func TestSessionRecorder_PendingFailure(t *testing.T) {
	for _, afterFlush := range []bool{false, true} {
		name := "write failed"
		if afterFlush {
			name = "flush reported failure after persisting"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				stream := recordHistory(t)
				down := true
				recorder := &sessionRecorder{
					Logger: logger.New(),
					stream: &brokenStream{
						Recorder:       stream,
						broken:         func() bool { return down && !afterFlush },
						failAfterFlush: func() bool { return down && afterFlush },
					},
					sampler: sampleIdleServer(func() error { return context.DeadlineExceeded }),
					maxAge:  time.Hour,
				}
				start := time.Now()
				recorder.record(ctx)
				down = false
				for range 2 {
					time.Sleep(sampleEvery)
					recorder.record(ctx)
				}
				assert.Equal(
					t,
					[]string{"failed 0: SQL Server did not answer in time"},
					storedRows(t, &stream.Stream, start),
				)
			})
		})
	}
}

func TestSessionRecorder_HistoryNotWritable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := recordHistory(t)
		start := time.Now()
		var began []time.Duration
		recorder := &sessionRecorder{
			Logger:   logger.New(),
			sampler:  sampleIdleServer(nil),
			distance: exactly(sampleEvery),
			stream: &brokenStream{
				Recorder: stream,
				broken: func() bool {
					now := time.Since(start)
					return now > 5*time.Second && now < time.Hour
				},
			},
			maxAge: 2 * time.Hour,
			fill: func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				began = append(began, time.Since(start))
				time.Sleep(7 * time.Second)
				fills := make([]mssqlfunc.GapFill, len(gaps))
				for i := range gaps {
					fills[i] = gaps[i].NotFilled("test")
				}
				return fills, nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour+15*time.Second)
		defer cancel()
		recorder.run(ctx)

		require.NoError(t, stream.Flush(t.Context()))
		assert.Equal(t, []string{
			"gap -7200-0 open",
			"gap -7200-0 not filled: test",
			"sample 0 for 10",
			"failed 10: the history could not be written",
			"gap 0-3600 open",
			"gap 0-3600 not filled: test",
			"sample 3600 for 10",
			"sample 3610 for 10",
		}, storedRows(t, &stream.Stream, start))
		assert.Equal(t, []time.Duration{0, time.Hour}, began, "no reads of the event files for nothing")
	})
}

// The journal goes on without a damaged file, so its samples and gaps leave the history while the recorder runs. That
// time has to become a gap, which can be filled again.
func TestSessionRecorder_DamagedJournal(t *testing.T) {
	const sampleAt = 70 * time.Second // a fill runs since the sample before this one
	tests := map[string]struct {
		archived  int // the second of the last sample in an older file, which stays
		damageAt  time.Duration
		fillTakes time.Duration
		failed    bool
	}{
		"a write fails, and a fill ends before the journal opens again": {
			archived:  10,
			damageAt:  sampleAt,
			fillTakes: 15 * time.Second,
			failed:    true,
		},
		"a write fails, and a fill ends after the journal opens again": {
			archived:  10,
			damageAt:  sampleAt,
			fillTakes: 25 * time.Second,
			failed:    true,
		},
		"the maintenance opens the journal again between two samples": {
			archived:  10,
			damageAt:  sampleAt + time.Second,
			fillTakes: 25 * time.Second,
		},
		"the new gap begins like the one that a fill reads": {
			archived:  20,
			damageAt:  sampleAt,
			fillTakes: 25 * time.Second,
			failed:    true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := sessionhistorytest.Run(t)
				policy := sessionhistory.DefaultPolicy()
				record := func() *sessionhistory.Recorder {
					stream, err := store.Record(t.Context(), "local", policy)
					require.NoError(t, err)
					return stream
				}
				stream := record()
				defer func() { stream.Release(t.Context()) }()
				start := time.Now()
				journal := &brokenStream{
					Recorder: stream,
					broken:   func() bool { return test.failed && time.Since(start) == test.damageAt },
				}
				// Switch owners just before the next Open. Only the recorder goroutine updates the wrapper.
				journal.beforeOpen = func() bool {
					switch elapsed := time.Since(start); {
					case elapsed == time.Duration(test.archived+10)*time.Second:
						policy.MaxDuration -= time.Hour // changing the limits reopens the journal
					case !test.failed && elapsed == sampleAt+sampleEvery:
						interruptJournal(t, stream)
					default:
						return false
					}
					stream.Release(t.Context())
					stream = record()
					journal.Recorder = stream
					return true
				}

				var filled []string
				recorder := &sessionRecorder{
					Logger: logger.New(),
					sampler: sampleIdleServer(func() error {
						switch elapsed := time.Since(start); elapsed {
						case 30 * time.Second, 40 * time.Second, 50 * time.Second:
							return errors.New("dial tcp")
						case test.damageAt:
							interruptJournal(t, stream)
						}
						return nil
					}),
					distance: exactly(sampleEvery),
					stream:   journal,
					maxAge:   time.Hour,
					fill: func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
						if len(filled) > 0 {
							time.Sleep(test.fillTakes)
						}
						fills := make([]mssqlfunc.GapFill, len(gaps))
						for i, gap := range gaps {
							fills[i] = gap.NotFilled("test")
							filled = append(filled, fmt.Sprintf(
								"%.0f-%.0f", gap.From.Sub(start).Seconds(), gap.To.Sub(start).Seconds(),
							))
						}
						return fills, nil
					},
				}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute-time.Second)
				defer cancel()
				recorder.run(ctx)

				require.NoError(t, stream.Flush(t.Context()))
				want := []string{
					"gap -3600-0 open",
					"gap -3600-0 not filled: test",
				}
				for at := 0; at <= test.archived; at += 10 {
					want = append(want, fmt.Sprintf("sample %d for 10", at))
				}
				if test.failed {
					want = append(want, "failed 70: the history could not be written")
				}
				assert.Equal(t, append(
					want,
					fmt.Sprintf("gap %d-80 open", test.archived),
					fmt.Sprintf("gap %d-80 not filled: test", test.archived),
					"sample 80 for 10",
					"sample 90 for 10",
					"sample 100 for 10",
					"sample 110 for 10",
				), storedRows(t, &stream.Stream, start))
				assert.Equal(t, []string{"-3600-0", "20-60", fmt.Sprintf("%d-80", test.archived)}, filled)
			})
		})
	}
}

// A write can fail after its rows are on disk, for example when a full disk has no space for the checkpoint. The next
// sample must trust the committed marker and fill its gap only once.
func TestSessionRecorder_GapOfFailedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := recordHistory(t)
		start := time.Now()
		var filled []string
		recorder := &sessionRecorder{
			Logger:   logger.New(),
			distance: exactly(sampleEvery),
			sampler: sampleIdleServer(func() error {
				if elapsed := time.Since(start); elapsed > 5*time.Second && elapsed < 35*time.Second {
					return errors.New("dial tcp")
				}
				return nil
			}),
			stream: &brokenStream{
				Recorder:       stream,
				broken:         func() bool { return false },
				failAfterFlush: func() bool { return time.Since(start) == 40*time.Second },
			},
			maxAge: time.Hour,
			fill: func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				fills := make([]mssqlfunc.GapFill, len(gaps))
				for i, gap := range gaps {
					fills[i] = gap.NotFilled("test")
					filled = append(filled, fmt.Sprintf(
						"%.0f-%.0f", gap.From.Sub(start).Seconds(), gap.To.Sub(start).Seconds(),
					))
				}
				return fills, nil
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 65*time.Second)
		defer cancel()
		recorder.run(ctx)

		assert.Contains(t, storedRows(t, &stream.Stream, start), "gap 0-40 open", "the write that failed has stored it")
		assert.Equal(t, []string{"-3600-0", "0-40"}, filled)
	})
}

// interruptJournal ends the writer and leaves the active file as an interrupted write does: still in use, and with an
// incomplete last object. Readers show its other rows until the journal opens again.
func interruptJournal(t *testing.T, stream *sessionhistory.Recorder) {
	t.Helper()
	files := func() []string {
		found, err := filepath.Glob(filepath.Join(stream.Dir(), "*", "session-history*.journal"))
		require.NoError(t, err)
		return found
	}
	before := files()
	active := before[slices.IndexFunc(before, func(path string) bool { return !strings.Contains(path, "@") })]
	content, err := os.ReadFile(active)
	require.NoError(t, err)

	require.NoError(t, stream.AddSample(t.Context(), sessionhistory.Sample{
		Time: time.Unix(-1, 0),
	}, nil))
	require.Error(t, stream.Flush(t.Context()), "the journal takes no such time, so its writer ends")
	for _, path := range files() {
		if !slices.Contains(before, path) {
			require.NoError(t, os.Remove(path), "the file that the writer has closed")
		}
	}

	const tailObjectOffset, objectHeaderSize = 136, 16
	tail := binary.LittleEndian.Uint64(content[tailObjectOffset:])
	clear(content[tail : tail+objectHeaderSize])
	require.NoError(t, os.WriteFile(active, content, 0o640))
}

func TestSessionRecorder_FillNotStored(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorder := &sessionRecorder{
			Logger: logger.New(),
		}
		var waits []time.Duration
		for range 5 {
			recorder.finishFill(t.Context(), gapFillResult{
				storageErr: errors.New("no space left on device"),
			})
			waits = append(waits, time.Until(recorder.nextFill))
		}
		assert.Equal(t, []time.Duration{
			time.Minute, 5 * time.Minute, 15 * time.Minute, 15 * time.Minute, 15 * time.Minute,
		}, waits)
	})
}

type unreadableHeads struct{ sessionStream }

func (unreadableHeads) Heads(context.Context, time.Time) iter.Seq2[sessionhistory.StoredSession, error] {
	return func(yield func(sessionhistory.StoredSession, error) bool) {
		yield(sessionhistory.StoredSession{}, errors.New("input/output error"))
	}
}

// Without the blockers of the samples, the reports would show them as others. So the gap waits for the next read.
func TestSessionRecorder_BlockersNotRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := recordHistory(t)
		from := time.Now().Add(-10 * time.Minute)
		gap := sessionhistory.Gap{
			From:       from,
			To:         from.Add(time.Minute),
			ServerFrom: from,
			ServerTo:   from.Add(time.Minute),
			Time:       from.Add(time.Minute),
			Result:     sessionhistory.GapOpen,
		}
		require.NoError(t, stream.AddGap(t.Context(), gap))
		r := sessionRecorder{
			Logger:  logger.New(),
			stream:  unreadableHeads{stream},
			maxAge:  time.Hour,
			resumed: true,
			last: &sessionhistory.Sample{
				Time: time.Now(),
			},
			gaps: []sessionhistory.Gap{gap},
			fill: func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				fill := gaps[0].NotFilled("test")
				fill.Samples = make([]mssqlfunc.ReportSample, 1)
				return []mssqlfunc.GapFill{fill}, nil
			},
		}
		require.NoError(t, stream.Flush(t.Context()))
		r.startFill(t.Context())
		require.NotNil(t, r.filling)
		r.finishFill(t.Context(), <-r.filling)
		assert.Len(t, r.gaps, 1)
		assert.Equal(t, time.Minute, time.Until(r.nextFill))
	})
}

// Only the threshold before and after a gap tells whether SQL Server reported during it.
func TestSessionRecorder_GapThreshold(t *testing.T) {
	known := func(d time.Duration) sessionhistory.Threshold {
		return sessionhistory.Threshold{
			Duration: d,
			Known:    true,
		}
	}
	tests := map[string]struct {
		before, after, want sessionhistory.Threshold
	}{
		"the same":     {before: known(time.Second), after: known(time.Second), want: known(time.Second)},
		"always off":   {before: known(0), after: known(0), want: known(0)},
		"turned on":    {before: known(0), after: known(time.Second)},
		"not readable": {after: known(time.Second)},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			recorder := &sessionRecorder{
				last: &sessionhistory.Sample{
					Time:       now.Add(-time.Hour),
					ServerTime: now.Add(-time.Hour),
					Threshold:  test.before,
				},
			}
			gap := recorder.gapBefore(sessionhistory.Sample{
				Time:       now,
				ServerTime: now,
				Threshold:  test.after,
			})
			require.NotNil(t, gap)
			assert.Equal(t, test.want, gap.Threshold)
		})
	}
}

// exactly is a distance between samples that never changes, so that a test knows their times.
func exactly(d time.Duration) func() time.Duration { return func() time.Duration { return d } }

type samplerFunc func(context.Context) (sessionhistory.Sample, []sessionhistory.Session, error)

func (f samplerFunc) Read(ctx context.Context) (sessionhistory.Sample, []sessionhistory.Session, error) {
	return f(ctx)
}

// sampleIdleServer finds no sessions. The sample fails with the error of fail, which can be nil.
func sampleIdleServer(fail func() error) samplerFunc {
	return func(context.Context) (sessionhistory.Sample, []sessionhistory.Session, error) {
		if fail != nil {
			if err := fail(); err != nil {
				return sessionhistory.Sample{}, nil, err
			}
		}
		return sessionhistory.Sample{
			Source:     sessionhistory.SourceAgent,
			ServerTime: time.Now(),
		}, nil, nil
	}
}

// recordHistory returns the history of a job in a store of its own.
func recordHistory(t *testing.T) *sessionhistory.Recorder {
	t.Helper()
	stream, err := sessionhistorytest.Run(t).Record(t.Context(), "local", sessionhistory.DefaultPolicy())
	require.NoError(t, err)
	t.Cleanup(func() { stream.Release(context.Background()) })
	return stream
}

func TestCollector_Run(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := sessionhistorytest.Run(t)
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
		// When times coincide, show the outage just before its recovered sample.
		rows = append(rows, row{g.To.Add(-time.Nanosecond), text})
	}
	slices.SortStableFunc(rows, func(a, b row) int { return a.at.Compare(b.at) })
	texts := make([]string, len(rows))
	for i := range rows {
		texts[i] = rows[i].text
	}
	return texts
}

// A process can stop before either the gap or the sample reaches the journal.
type interruptedStream struct {
	*sessionhistory.Recorder
	beforeGap bool
}

func (s interruptedStream) AddGap(ctx context.Context, gap sessionhistory.Gap) error {
	if s.beforeGap {
		return errors.New("stop before gap")
	}
	return s.Recorder.AddGap(ctx, gap)
}

func (s interruptedStream) AddSample(
	ctx context.Context,
	sample sessionhistory.Sample,
	sessions []sessionhistory.Session,
) error {
	if !s.beforeGap {
		return errors.New("stop before sample")
	}
	return s.Recorder.AddSample(ctx, sample, sessions)
}

func TestSessionRecorder_InterruptedRecovery(t *testing.T) {
	for name, beforeGap := range map[string]bool{"before gap": true, "before sample": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := sessionhistorytest.Run(t)
				record := func() *sessionhistory.Recorder {
					stream, err := store.Record(t.Context(), "local", sessionhistory.DefaultPolicy())
					require.NoError(t, err)
					return stream
				}
				start := time.Now()
				sampler := sampleIdleServer(nil)
				first := record()
				require.NoError(t, first.AddSample(t.Context(), sessionhistory.Sample{
					ID:         "first",
					Source:     sessionhistory.SourceAgent,
					Time:       start,
					ServerTime: start,
					Interval:   sampleEvery,
				}, nil))
				require.NoError(t, first.Flush(t.Context()))
				time.Sleep(time.Minute)
				r := sessionRecorder{
					Logger:  logger.New(),
					sampler: sampler,
					maxAge:  time.Hour,
					stream: interruptedStream{
						Recorder:  first,
						beforeGap: beforeGap,
					},
				}
				r.record(t.Context())
				require.NoError(t, first.Flush(t.Context()))
				first.Release(t.Context())
				time.Sleep(sampleEvery)
				next := record()
				defer next.Release(t.Context())
				restarted := sessionRecorder{
					Logger:  logger.New(),
					sampler: sampler,
					stream:  next,
					maxAge:  time.Hour,
				}
				restarted.record(t.Context())
				gaps, err := next.OpenGaps(t.Context(), time.Time{})
				require.NoError(t, err)
				require.Len(t, gaps, 1)
				assert.True(t, gaps[0].From.Equal(start))
				assert.True(t, gaps[0].ServerTo.Equal(time.Now()), "read through the first recovered sample")
				require.Len(t, restarted.gaps, 1)
				assert.True(t, restarted.gaps[0].From.Equal(gaps[0].From))
				assert.True(t, restarted.gaps[0].To.Equal(gaps[0].To))
			})
		})
	}
}

func TestSessionRecorder_InterruptedFirstSample(t *testing.T) {
	for name, nextServer := range map[string]string{
		"increased retention": "initial",
		"changed server":      "replacement",
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				store := sessionhistorytest.Run(t)
				policy := sessionhistory.DefaultPolicy()
				policy.MaxDuration = 24 * time.Hour
				first, err := store.Record(t.Context(), "local", policy)
				require.NoError(t, err)
				start := time.Now().Add(-policy.MaxDuration)
				server := "initial"
				sampler := samplerFunc(func(context.Context) (sessionhistory.Sample, []sessionhistory.Session, error) {
					return sessionhistory.Sample{
						Source:     sessionhistory.SourceAgent,
						Server:     sessionhistory.Server{Name: server},
						ServerTime: time.Now(),
					}, nil, nil
				})
				r := sessionRecorder{
					Logger: logger.New(), sampler: sampler, maxAge: policy.MaxDuration,
					stream: interruptedStream{Recorder: first},
				}
				r.record(t.Context())
				require.NoError(t, first.Flush(t.Context()))
				first.Release(t.Context())
				time.Sleep(sampleEvery)

				server = nextServer
				policy.MaxDuration = 30 * 24 * time.Hour
				next, err := store.Record(t.Context(), "local", policy)
				require.NoError(t, err)
				defer next.Release(t.Context())
				restarted := sessionRecorder{
					Logger: logger.New(), sampler: sampler, maxAge: policy.MaxDuration, stream: next,
				}
				restarted.record(t.Context())
				gaps, err := next.OpenGaps(t.Context(), time.Time{})
				require.NoError(t, err)
				if nextServer != "initial" {
					assert.Empty(t, gaps)
					assert.Empty(t, restarted.gaps)
					var last sessionhistory.Gap
					for g, err := range next.Gaps(t.Context(), time.Time{}) {
						require.NoError(t, err)
						last = g
					}
					assert.True(t, last.From.Equal(start))
					assert.Equal(t, sessionhistory.GapNotFilled, last.Result)
					assert.Contains(t, last.Reason, "another server")
					return
				}
				require.Len(t, gaps, 1)
				assert.True(t, gaps[0].From.Equal(start))
				assert.True(t, gaps[0].To.Equal(time.Now()))
				require.Len(t, restarted.gaps, 1)
				assert.True(t, restarted.gaps[0].From.Equal(gaps[0].From))
				assert.True(t, restarted.gaps[0].To.Equal(gaps[0].To))
			})
		})
	}
}

func TestSessionRecorder_RetryPerGap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := recordHistory(t)
		start := time.Now()
		attempts := make(map[int][]time.Duration)
		r := sessionRecorder{
			Logger:   logger.New(),
			distance: exactly(sampleEvery),
			stream:   stream,
			maxAge:   time.Hour,
			sampler: sampleIdleServer(func() error {
				if elapsed := time.Since(start); elapsed >= 8*time.Minute && elapsed < 9*time.Minute {
					return errors.New("outage")
				}
				return nil
			}),
			fill: func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				for _, gap := range gaps {
					second := int(gap.From.Sub(start).Seconds())
					attempts[second] = append(attempts[second], time.Since(start))
				}
				return nil, errors.New("transient read failure")
			},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 31*time.Minute)
		defer cancel()
		r.run(ctx)
		synctest.Wait()
		assert.Equal(t, map[int][]time.Duration{
			-3600: {0, time.Minute, 6 * time.Minute, 21 * time.Minute},
			470:   {9 * time.Minute, 10 * time.Minute, 15 * time.Minute, 30 * time.Minute},
		}, attempts)
		open, err := stream.OpenGaps(t.Context(), time.Time{})
		require.NoError(t, err)
		assert.Empty(t, open)
	})
}

func TestSessionRecorder_FailedIsolatedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		stream := recordHistory(t)
		now := time.Now()
		db, mock := newMockDB(t)
		start := now.Add(-time.Hour)
		mock.ExpectQuery("dm_os_sys_info").WillReturnRows(sqlmock.NewRows(make([]string, 9)).
			AddRow(now, "sql", start, "16.0.1.1", 3, 10, 0, 0, 0))
		mock.ExpectQuery("sys.server_event_sessions").WillReturnRows(sqlmock.NewRows(make([]string, 9)).
			AddRow(start, 5000, "events.xel", true, false, start, 0, "events_0_134000000000000000.xel", "blocked"))
		// The batch times out, then the oldest gap times out on its own.
		for range 2 {
			mock.ExpectQuery("fn_xe_file_target_read_file").
				WillDelayFor(time.Minute).
				WillReturnRows(sqlmock.NewRows(make([]string, 3)))
		}
		filler := mssqlfunc.NewGapFiller(db, "blocked")
		r := sessionRecorder{
			Logger: logger.New(), stream: stream, maxAge: time.Hour,
			resumed: true, last: &sessionhistory.Sample{Time: now}, fill: filler.Fill,
		}
		for _, age := range []time.Duration{30 * time.Minute, 10 * time.Minute} {
			from := now.Add(-age)
			gap := sessionhistory.Gap{
				From: from, To: from.Add(time.Minute), Time: from.Add(time.Minute), Server: sessionhistory.Server{Name: "sql"},
				ServerFrom: from, ServerTo: from.Add(time.Minute), Result: sessionhistory.GapOpen,
			}
			require.NoError(t, stream.AddGap(ctx, gap))
			r.gaps = append(r.gaps, gap)
		}
		require.NoError(t, stream.Flush(ctx))
		r.startFill(ctx)
		result := <-r.filling
		r.filling = nil
		require.Error(t, result.err)
		require.NoError(t, mock.ExpectationsWereMet())
		r.finishFill(ctx, result)

		// The next attempt should read the second gap immediately, while the first backs off.
		r.fill = func(context.Context, []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) { return nil, nil }
		r.startFill(ctx)
		require.NotNil(t, r.filling)
		next := <-r.filling
		require.Len(t, next.gaps, 1)
		assert.Equal(t, r.gaps[1].From, next.gaps[0].From)
	})
}

func TestSessionRecorder_BatchLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stream := recordHistory(t)
		r := sessionRecorder{
			Logger:  logger.New(),
			stream:  stream,
			maxAge:  time.Hour,
			resumed: true,
			last: &sessionhistory.Sample{
				Time: time.Now(),
			},
			fill: func(_ context.Context, gaps []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
				return nil, errors.New("transient read failure")
			},
		}
		for i := 0; i <= mssqlfunc.ReportReadMaxGaps; i++ {
			from := time.Now().Add(-time.Hour + time.Duration(i)*time.Minute)
			gap := sessionhistory.Gap{
				From:       from,
				To:         from.Add(time.Minute),
				ServerFrom: from,
				ServerTo:   from.Add(time.Minute),
				Time:       from.Add(time.Minute),
				Result:     sessionhistory.GapOpen,
			}
			require.NoError(t, stream.AddGap(t.Context(), gap))
			r.gaps = append(r.gaps, gap)
		}
		require.NoError(t, stream.Flush(t.Context()))
		for _, size := range []int{mssqlfunc.ReportReadMaxGaps, 1} {
			r.startFill(t.Context())
			require.NotNil(t, r.filling)
			attempt := <-r.filling
			r.filling = nil
			require.Len(t, attempt.gaps, size)
			r.finishFill(t.Context(), attempt)
		}
		r.startFill(t.Context())
		assert.Nil(t, r.filling, "both batches are backing off")
		gaps, err := stream.OpenGaps(t.Context(), time.Time{})
		require.NoError(t, err)
		assert.Len(t, gaps, mssqlfunc.ReportReadMaxGaps+1)
	})
}

type stalledHistoryRead struct {
	sessionStream
	started, resume chan struct{}
}

func (s stalledHistoryRead) LastSample(ctx context.Context) (*sessionhistory.Sample, error) {
	close(s.started)
	<-s.resume
	return nil, ctx.Err()
}

func TestSessionRecorder_CancelDuringRead(t *testing.T) {
	for name, stallResume := range map[string]bool{"resume": true, "fill": false} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				stream := recordHistory(t)
				started, resume := make(chan struct{}), make(chan struct{})
				defer close(resume)
				r := sessionRecorder{
					Logger:   logger.New(),
					distance: exactly(sampleEvery),
					stream:   stream,
					maxAge:   time.Hour,
					sampler:  sampleIdleServer(nil),
					fill: func(ctx context.Context, _ []mssqlfunc.ReportGap) ([]mssqlfunc.GapFill, error) {
						close(started)
						<-resume
						return nil, ctx.Err()
					},
				}
				if stallResume {
					r.stream = stalledHistoryRead{
						sessionStream: stream,
						started:       started,
						resume:        resume,
					}
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan struct{})
				go func() {
					defer close(done)
					r.run(ctx)
				}()
				<-started
				cancel()
				synctest.Wait()
				select {
				case <-done:
				default:
					t.Error("job cancellation waited for a stalled read")
				}
			})
		})
	}
}
