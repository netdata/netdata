// SPDX-License-Identifier: GPL-3.0-or-later

package jobruntime

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
)

// By default every collector chart sample ends with its run's start time
// (`END <seconds> <microseconds> 1`) and its BEGIN carries no interval, so the
// Agent places each sample at its collection time, whatever happened to the
// chart's earlier samples: a failed cycle, a cycle that did not observe the chart
// or a rejected host scope.
func TestJobV2ChartSampleTimes(t *testing.T) {
	type run struct {
		failed     bool // the collector returns an error
		skipIdle   bool // the idle chart's series are not written
		rejectNode bool // the node scope's output is rejected
	}
	// Runs are ten seconds apart. Keys are "<host>/<chart>"; the default host is "".
	runs := []run{{}, {}, {failed: true}, {skipIdle: true}, {}, {rejectNode: true}, {}}
	node := metrix.HostScope{
		ScopeKey: "node",
		GUID:     sharedGUID,
		Hostname: "node",
	}

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		at := func(s int) string { return endAt(start.Add(time.Duration(s) * time.Second)) }
		want := []map[string]string{
			{"/workers_busy": at(0), "/workers_idle": at(0), "node/workers_busy": at(0)},
			{"/workers_busy": at(10), "/workers_idle": at(10), "node/workers_busy": at(10)},
			{},
			{"/workers_busy": at(30), "node/workers_busy": at(30)},
			{"/workers_busy": at(40), "/workers_idle": at(40), "node/workers_busy": at(40)},
			{"/workers_busy": at(50), "/workers_idle": at(50)},
			{"/workers_busy": at(60), "/workers_idle": at(60), "node/workers_busy": at(60)},
		}
		var out bytes.Buffer
		var current run
		output := writeFunc(func(payload []byte) (int, error) {
			if current.rejectNode && bytes.Contains(payload, []byte("HOST '"+sharedGUID+"'")) {
				return 0, errors.New("node output rejected")
			}
			return out.Write(payload)
		})
		store := metrix.NewCollectorStore()
		job := NewJobV2(JobV2Config{
			PluginName: "go.d",
			ModuleName: "test",
			Name:       "job",
			FullName:   "test_job",
			Module: &mockModuleV2{
				store:    store,
				template: chartTemplateV2BusyIdle(),
				collectFunc: func(context.Context) error {
					if current.failed {
						return errors.New("scrape failed")
					}
					meter := store.Write().SnapshotMeter("apache")
					meter.Gauge("workers_busy").Observe(7)
					if !current.skipIdle {
						meter.Gauge("workers_idle").Observe(3)
					}
					meter.WithHostScope(node).Gauge("workers_busy").Observe(5)
					return nil
				},
			},
			Out:         output,
			UpdateEvery: 10,
		})
		require.NoError(t, job.AutoDetectionManaged(context.Background()))

		var got []map[string]string
		for i, r := range runs {
			if i > 0 {
				time.Sleep(10 * time.Second)
			}
			current = r
			out.Reset()
			job.runOnce()
			got = append(got, collectorSampleTimes(out.String(), "test_job"))
		}
		assert.Equal(t, want, got)
	})
}

func TestJobV2ScheduledSampleTimes(t *testing.T) {
	for name, scheduled := range map[string]bool{"run start": false, "scheduled": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var out bytes.Buffer
				store := metrix.NewCollectorStore()
				job := NewJobV2(JobV2Config{
					PluginName: "test", ModuleName: "test", Name: "job", FullName: "test_job",
					Out: &out, UseTickTime: scheduled,
					Module: &mockModuleV2{
						store: store, template: chartTemplateV2BusyIdle(),
						collectFunc: func(context.Context) error {
							store.Write().SnapshotMeter("apache").Gauge("workers_busy").Observe(28)
							return nil
						},
					},
				})
				require.NoError(t, job.AutoDetectionManaged(context.Background()))
				run := NewManagedRun(context.Background(), nil)
				done := make(chan struct{})
				go func() {
					defer close(done)
					job.StartManaged(run)
				}()
				defer func() { run.Stop(nil); <-done }()
				synctest.Wait()

				start := time.Now()
				// A late run and a catch-up run start in the same second.
				// Also skip a tick and deliver a reversed wall-clock time.
				for _, step := range []struct{ tick, actual int }{
					{0, 980}, {1000, 2042}, {2000, 2982}, {4000, 4980}, {3250, 5980},
				} {
					out.Reset()
					at := start.Add(time.Duration(step.tick) * time.Millisecond)
					actual := start.Add(time.Duration(step.actual) * time.Millisecond)
					time.Sleep(time.Until(actual))
					job.TickAt(int(at.Unix()), at)
					synctest.Wait()
					want := actual
					if scheduled {
						want = at.Truncate(time.Second)
					}
					samples := sampleTimes(out.String())
					assert.Equal(t, endAt(want), samples["/test_job.workers_busy"])
					assert.Equal(t, endAt(actual), samples["/netdata.test_test_job_data_collection_status"])
					assert.Equal(t, endAt(actual), samples["/netdata.test_test_job_data_collection_duration"])
				}
			})
		})
	}
}

// Ticks arrive some milliseconds after the second. With the job's delay added, such a
// tick can reach the next second, but its sample still belongs to its own.
func TestJobV2ScheduledSampleTimesWithOffset(t *testing.T) {
	late := []time.Duration{0, 2 * time.Millisecond, 20 * time.Millisecond, 15 * time.Millisecond, 12 * time.Millisecond, 0}
	for name, test := range map[string]struct {
		updateEvery int
		offset      time.Duration
		want        []int // seconds
	}{
		"every second":      {updateEvery: 1, offset: 990 * time.Millisecond, want: []int{0, 1, 2, 3, 4, 5}},
		"every two seconds": {updateEvery: 2, offset: 990 * time.Millisecond, want: []int{0, 2, 4}},
		"with a phase":      {updateEvery: 2, offset: 1990 * time.Millisecond, want: []int{1, 3, 5}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var got []string
				store := metrix.NewCollectorStore()
				job := NewJobV2(JobV2Config{
					PluginName: "test", ModuleName: "test", Name: "job", FullName: "test_job",
					UpdateEvery: test.updateEvery, CollectionOffset: test.offset, UseTickTime: true,
					Out: writeFunc(func(frame []byte) (int, error) {
						if end, ok := collectorSampleTimes(string(frame), "test_job")["/workers_busy"]; ok {
							got = append(got, end)
						}
						return len(frame), nil
					}),
					Module: &mockModuleV2{
						store: store, template: chartTemplateV2BusyIdle(),
						collectFunc: func(context.Context) error {
							store.Write().SnapshotMeter("apache").Gauge("workers_busy").Observe(28)
							return nil
						},
					},
				})
				require.NoError(t, job.AutoDetectionManaged(context.Background()))
				run := NewManagedRun(context.Background(), nil)
				done := make(chan struct{})
				go func() {
					defer close(done)
					job.StartManaged(run)
				}()
				defer func() { run.Stop(nil); <-done }()
				synctest.Wait()

				start := time.Now()
				for clock, delay := range late {
					at := start.Add(time.Duration(clock)*time.Second + delay)
					time.Sleep(time.Until(at))
					job.TickAt(clock, at)
				}
				time.Sleep(time.Second)
				synctest.Wait()

				want := make([]string, 0, len(test.want))
				for _, second := range test.want {
					want = append(want, endAt(start.Add(time.Duration(second)*time.Second)))
				}
				assert.Equal(t, want, got)
			})
		})
	}
}

// A scrape slower than the update interval drops the next tick and delivers its
// sample late; the Agent would re-anchor the chart to that late receipt time if
// the sample did not carry its collection time.
func TestJobV2ChartSampleTimesAfterSlowScrape(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		got := map[string][]string{}
		out := writeFunc(func(frame []byte) (int, error) {
			for key, end := range collectorSampleTimes(string(frame), "test_job") {
				got[key] = append(got[key], end)
			}
			return len(frame), nil
		})
		store := metrix.NewCollectorStore()
		job := NewJobV2(JobV2Config{
			PluginName:  "go.d",
			ModuleName:  "test",
			Name:        "job",
			FullName:    "test_job",
			UpdateEvery: 10,
			Out:         out,
			Module: &mockModuleV2{
				store:    store,
				template: chartTemplateV2BusyIdle(),
				collectFunc: func(context.Context) error {
					offset := time.Since(start)
					meter := store.Write().SnapshotMeter("apache")
					meter.Gauge("workers_busy").Observe(7)
					if offset != 30*time.Second {
						meter.Gauge("workers_idle").Observe(3)
					}
					if offset == 10*time.Second {
						time.Sleep(15 * time.Second)
					}
					return nil
				},
			},
		})
		require.NoError(t, job.AutoDetectionManaged(context.Background()))
		run := NewManagedRun(context.Background(), nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			job.StartManaged(run)
		}()
		defer func() { run.Stop(nil); <-done }()
		synctest.Wait()

		// Ticks every ten seconds; the tick at 20 s arrives while run 10 s is busy.
		for clock := 10; clock <= 70; clock += 10 {
			job.Tick(clock)
			synctest.Wait()
			if clock < 70 {
				time.Sleep(10 * time.Second)
			}
		}
		at := func(s int) string { return endAt(start.Add(time.Duration(s) * time.Second)) }
		assert.Equal(t, map[string][]string{
			"/workers_busy": {at(0), at(10), at(30), at(40), at(50), at(60)},
			"/workers_idle": {at(0), at(10), at(40), at(50), at(60)},
		}, got)
	})
}

// V1 collector charts follow the same rule. A failed run (empty metrics), a
// SkipGaps chart without values, a vnode run without values (its frame is dropped)
// and a rejected write deliver no sample; a chart without values still delivers an
// empty sample.
func TestJobV1ChartSampleTimes(t *testing.T) {
	type run struct {
		failed   bool // Collect returns no metrics
		noSparse bool // the SkipGaps chart's dimension is missing
		reject   bool // the collector frame is rejected
	}
	runs := []run{{}, {failed: true}, {noSparse: true}, {reject: true}, {}}

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		at := func(s int) string { return endAt(start.Add(time.Duration(s) * time.Second)) }
		want := []map[string]string{
			{"/work": at(0), "/empty": at(0), "/sparse": at(0)},
			{},
			{"/work": at(20), "/empty": at(20)},
			{},
			{"/work": at(40), "/empty": at(40), "/sparse": at(40)},
		}
		var out bytes.Buffer
		var current run
		output := writeFunc(func(payload []byte) (int, error) {
			if current.reject && bytes.Contains(payload, []byte("test_job.work")) {
				return 0, errors.New("collector output rejected")
			}
			return out.Write(payload)
		})
		charts := v1SampleTimeCharts()
		job := NewJob(JobConfig{
			PluginName: "go.d",
			ModuleName: "test",
			Name:       "job",
			FullName:   "test_job",
			Module: &collectorapi.MockCollectorV1{
				ChartsFunc: func() *collectorapi.Charts { return &charts },
				CollectFunc: func(context.Context) map[string]int64 {
					if current.failed {
						return nil
					}
					mx := map[string]int64{"value": 7}
					if !current.noSparse {
						mx["sparse"] = 1
					}
					return mx
				},
			},
			Out:         output,
			UpdateEvery: 10,
		})
		require.NoError(t, job.AutoDetectionManaged(context.Background()))

		var got []map[string]string
		for i, r := range runs {
			if i > 0 {
				time.Sleep(10 * time.Second)
			}
			current = r
			out.Reset()
			job.runOnce()
			got = append(got, collectorSampleTimes(out.String(), "test_job"))
		}
		assert.Equal(t, want, got)
	})

	t.Run("vnode run without values", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var out bytes.Buffer
			charts := v1SampleTimeCharts()
			values := true
			job := NewJob(JobConfig{
				PluginName: "go.d",
				ModuleName: "test",
				Name:       "job",
				FullName:   "test_job",
				Module: &collectorapi.MockCollectorV1{
					ChartsFunc: func() *collectorapi.Charts { return &charts },
					CollectFunc: func(context.Context) map[string]int64 {
						if values {
							return map[string]int64{"value": 7, "sparse": 1}
						}
						return map[string]int64{"other": 1}
					},
				},
				Out:         &out,
				UpdateEvery: 10,
				Vnode: vnodes.VirtualNode{
					Name:     "device",
					Hostname: "device",
					GUID:     sharedGUID,
				},
			})
			require.NoError(t, job.AutoDetectionManaged(context.Background()))
			job.runOnce() // creates the charts
			require.NotEmpty(t, collectorSampleTimes(out.String(), "test_job"))
			time.Sleep(10 * time.Second)
			values = false
			out.Reset()
			job.runOnce()
			assert.Empty(t, collectorSampleTimes(out.String(), "test_job"))
		})
	})
}

func TestJobCollectionOffset(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const offset = 150 * time.Millisecond
				start := time.Now()
				calls := make(chan time.Duration, 4)
				durations := []time.Duration{900 * time.Millisecond, 1200 * time.Millisecond, 1900 * time.Millisecond, 0}
				collect := func() {
					calls <- time.Since(start)
					if len(durations) > 0 {
						time.Sleep(durations[0])
						durations = durations[1:]
					}
				}
				output := make(chan map[string]string, 4)
				out := writeFunc(func(frame []byte) (int, error) {
					if samples := collectorSampleTimes(string(frame), "test_job"); len(samples) > 0 {
						output <- samples
					}
					return len(frame), nil
				})
				checkStart := func(elapsed time.Duration) {
					t.Helper()
					require.Len(t, calls, 1)
					require.Equal(t, elapsed, <-calls)
				}
				checkSample := func(elapsed time.Duration) {
					t.Helper()
					require.Len(t, output, 1)
					for _, end := range <-output {
						assert.Equal(t, endAt(start.Add(elapsed)), end)
					}
				}

				job := newOffsetTestJob(version, 1, offset, out, func() bool {
					collect()
					return true
				})

				require.NoError(t, job.AutoDetectionManaged(context.Background()))
				run := NewManagedRun(context.Background(), nil)
				done := make(chan struct{})
				go func() {
					defer close(done)
					job.StartManaged(run)
				}()
				defer func() { run.Stop(nil); <-done }()
				synctest.Wait()

				// Job dispatch is late. Its deadline remains relative to the original tick.
				time.Sleep(50 * time.Millisecond)
				job.TickAt(0, start)
				synctest.Wait()
				require.Empty(t, calls)
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				checkStart(offset)

				time.Sleep(time.Second - offset)
				job.TickAt(1, time.Now()) // busy at the tick, free before the scheduled start
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				require.Empty(t, calls)
				checkSample(offset)
				time.Sleep(offset - 100*time.Millisecond)
				synctest.Wait()
				checkStart(time.Second + offset)

				time.Sleep(time.Second - offset)
				job.TickAt(2, time.Now()) // the previous collection spans this scheduled start
				time.Sleep(time.Second)
				synctest.Wait()
				require.Empty(t, calls)
				checkSample(time.Second + offset)

				job.TickAt(3, time.Now())
				synctest.Wait()
				require.Empty(t, calls)
				time.Sleep(offset)
				synctest.Wait()
				checkStart(3*time.Second + offset)

				// Two ticks arrive while the third run is busy. The first deadline is
				// missed, and collection resumes at the second deadline.
				time.Sleep(time.Second - offset)
				job.TickAt(4, time.Now())
				time.Sleep(time.Second)
				job.TickAt(5, time.Now())
				time.Sleep(100 * time.Millisecond)
				synctest.Wait()
				require.Empty(t, calls)
				checkSample(3*time.Second + offset)
				time.Sleep(offset - 100*time.Millisecond)
				synctest.Wait()
				checkStart(5*time.Second + offset)
				checkSample(5*time.Second + offset)

				time.Sleep(time.Second - offset)
				job.TickAt(6, time.Now())
				synctest.Wait()
				run.Stop(nil)
				<-done
				require.Empty(t, calls)
			})
		})
	}
}

func TestJobCollectionPhase(t *testing.T) {
	for _, version := range []string{"v1", "v2"} {
		t.Run(version, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := make(chan time.Duration, 4)
				// The whole seconds of the offset select the ticks; the rest
				// delays the collection after each selected tick, measured from
				// when that tick arrives.
				job := newOffsetTestJob(version, 5, 2250*time.Millisecond, io.Discard, func() bool {
					calls <- time.Since(start)
					return true
				})
				require.NoError(t, job.AutoDetectionManaged(context.Background()))
				run := NewManagedRun(context.Background(), nil)
				done := make(chan struct{})
				go func() {
					defer close(done)
					job.StartManaged(run)
				}()
				defer func() { run.Stop(nil); <-done }()
				synctest.Wait()

				for clock := range 13 {
					var late time.Duration
					if clock == 2 {
						late = 300 * time.Millisecond // a scheduler pause delays the first selected tick
					}
					time.Sleep(late)
					job.TickAt(clock, time.Now())
					time.Sleep(time.Second - late)
					synctest.Wait()
				}

				require.Len(t, calls, 3)
				for _, want := range []time.Duration{2550 * time.Millisecond, 7250 * time.Millisecond, 12250 * time.Millisecond} {
					require.Equal(t, want, <-calls)
				}
			})
		})
	}
}

func TestJobCollectionOffsetAfterRetryRecovery(t *testing.T) {
	tests := map[string]struct {
		interval  int
		offset    time.Duration
		firstTick int
		lastTick  int
		recovery  time.Duration
		wantTicks []int
	}{
		"recovery between base tick and deadline": {
			interval:  1,
			offset:    150 * time.Millisecond,
			firstTick: 0,
			lastTick:  7,
			recovery:  900 * time.Millisecond,
			wantTicks: []int{0, 1, 2, 3, 4, 6, 7},
		},
		"recovery before the deadline of a phase-shifted tick": {
			interval:  11,
			offset:    2500 * time.Millisecond,
			firstTick: 255,
			lastTick:  344,
			recovery:  36700 * time.Millisecond,
			// The phase is 2 ticks. Five failures make the retry period 38
			// ticks, so the sixth attempt waits for tick 306. The run recovers
			// after tick 343 arrives and before its deadline, and that tick is
			// due at normal cadence. Tick 344 is due only at retry cadence.
			wantTicks: []int{255, 266, 277, 288, 299, 306, 343},
		},
	}
	for name, test := range tests {
		for _, version := range []string{"v1", "v2"} {
			t.Run(name+"/"+version, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					calls := make(chan time.Duration, 8)
					attempt := 0
					job := newOffsetTestJob(version, test.interval, test.offset, io.Discard, func() bool {
						attempt++
						calls <- time.Since(start)
						if attempt == 6 {
							time.Sleep(test.recovery)
						}
						return attempt >= 6
					})
					require.NoError(t, job.AutoDetectionManaged(context.Background()))
					run := NewManagedRun(context.Background(), nil)
					done := make(chan struct{})
					go func() {
						defer close(done)
						job.StartManaged(run)
					}()
					defer func() { run.Stop(nil); <-done }()
					synctest.Wait()

					for clock := test.firstTick; clock <= test.lastTick; clock++ {
						job.TickAt(clock, time.Now())
						time.Sleep(time.Second)
						synctest.Wait()
					}

					require.Len(t, calls, len(test.wantTicks))
					for _, tick := range test.wantTicks {
						require.Equal(t, time.Duration(tick-test.firstTick)*time.Second+test.offset%time.Second, <-calls)
					}
				})
			})
		}
	}
}

func TestCollectionOffsetRetainsDelayedBroadcasts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const offset = 150 * time.Millisecond
		start := time.Now()
		calls := make(chan time.Duration, 4)
		first := true
		job := newOffsetTestJob("v1", 1, offset, io.Discard, func() bool {
			calls <- time.Since(start)
			if first {
				first = false
				time.Sleep(900 * time.Millisecond)
			}
			return true
		})
		require.NoError(t, job.AutoDetectionManaged(context.Background()))
		run := NewManagedRun(context.Background(), nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			job.StartManaged(run)
		}()
		defer func() { run.Stop(nil); <-done }()
		synctest.Wait()

		job.TickAt(0, start)
		// A paused scheduler can broadcast several successive heartbeats close
		// together, even though the ticker aligned their original wake-ups.
		time.Sleep(950 * time.Millisecond)
		job.TickAt(1, time.Now())
		time.Sleep(20 * time.Millisecond)
		job.TickAt(2, time.Now())
		time.Sleep(34 * time.Millisecond)
		job.TickAt(3, time.Now())
		time.Sleep(96 * time.Millisecond)
		synctest.Wait()

		require.Len(t, calls, 2)
		require.Equal(t, offset, <-calls)
		require.Equal(t, 1100*time.Millisecond, <-calls)
	})
}

type offsetTestJob interface {
	AutoDetectionManaged(context.Context) error
	StartManaged(*ManagedRun)
	TickAt(int, time.Time)
}

func newOffsetTestJob(version string, interval int, offset time.Duration, out io.Writer, collect func() bool) offsetTestJob {
	if version == "v1" {
		charts := v1SampleTimeCharts()
		return NewJob(JobConfig{
			PluginName:       "go.d",
			ModuleName:       "test",
			Name:             "job",
			FullName:         "test_job",
			UpdateEvery:      interval,
			CollectionOffset: offset,
			Out:              out,
			Module: &collectorapi.MockCollectorV1{
				ChartsFunc: func() *collectorapi.Charts { return &charts },
				CollectFunc: func(context.Context) map[string]int64 {
					if !collect() {
						return nil
					}
					return map[string]int64{"value": 7, "sparse": 1}
				},
			},
		})
	}

	store := metrix.NewCollectorStore()
	return NewJobV2(JobV2Config{
		PluginName:       "go.d",
		ModuleName:       "test",
		Name:             "job",
		FullName:         "test_job",
		UpdateEvery:      interval,
		CollectionOffset: offset,
		Out:              out,
		Module: &mockModuleV2{
			store:    store,
			template: chartTemplateV2BusyIdle(),
			collectFunc: func(context.Context) error {
				if !collect() {
					return errors.New("scrape failed")
				}
				store.Write().SnapshotMeter("apache").Gauge("workers_busy").Observe(7)
				return nil
			},
		},
	})
}

func chartTemplateV2BusyIdle() string {
	return `
version: v1
groups:
  - family: Workers
    metrics:
      - apache.workers_busy
      - apache.workers_idle
    charts:
      - id: workers_busy
        title: Workers Busy
        context: workers_busy
        units: workers
        dimensions:
          - selector: apache.workers_busy
            name: busy
      - id: workers_idle
        title: Workers Idle
        context: workers_idle
        units: workers
        dimensions:
          - selector: apache.workers_idle
            name: idle
`
}

func v1SampleTimeCharts() collectorapi.Charts {
	return collectorapi.Charts{
		{ID: "work", Title: "Work", Units: "units", Dims: collectorapi.Dims{{ID: "value"}}},
		{ID: "empty", Title: "Empty", Units: "units", Dims: collectorapi.Dims{{ID: "missing"}}},
		{ID: "sparse", Title: "Sparse", Units: "units", SkipGaps: true, Dims: collectorapi.Dims{{ID: "sparse"}}},
	}
}

// collectorSampleTimes is sampleTimes for one job's collector charts, keyed
// "<host>/<chart id>" with the vnode GUID shown as "node"; job self charts are
// left out.
func collectorSampleTimes(wire, typeID string) map[string]string {
	out := make(map[string]string)
	for key, end := range sampleTimes(wire) {
		host, chart, _ := bytes.Cut([]byte(key), []byte("/"))
		id, ok := bytes.CutPrefix(chart, []byte(typeID+"."))
		if !ok {
			continue
		}
		h := string(host)
		if h == sharedGUID {
			h = "node"
		}
		out[h+"/"+string(id)] = end
	}
	return out
}

// Admission follows store commit, even if the first numeric sample never
// reaches the Agent. A failed collection emits nothing and preserves admission.
func TestJobV2OptionalGaugeSampleTimes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		store := metrix.NewCollectorStore()
		meter := store.Write().SnapshotMeter("apache")
		idle := meter.MeasureSetGauge("workers", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "idle"}))
		var out bytes.Buffer
		var reading map[string]float64
		var reject, failed, rejected bool
		job := NewJobV2(JobV2Config{
			PluginName:  "go.d",
			ModuleName:  "test",
			Name:        "job",
			FullName:    "test_job",
			UpdateEvery: 10,
			Out: writeFunc(func(frame []byte) (int, error) {
				if reject && bytes.Contains(frame, []byte("SET 'idle' = 3")) {
					rejected = true
					return 0, errors.New("output rejected")
				}
				return out.Write(frame)
			}),
			Module: &mockModuleV2{
				store:    store,
				template: chartTemplateV2BusyIdle(),
				collectFunc: func(context.Context) error {
					meter.Gauge("workers_busy").Observe(7)
					idle.ObserveOptional(reading)
					if failed {
						return errors.New("scrape failed")
					}
					return nil
				},
			},
		})
		require.NoError(t, job.AutoDetectionManaged(t.Context()))
		for i, run := range []struct {
			fields         map[string]float64
			reject, failed bool
			want           string
		}{
			{}, // cold
			{fields: map[string]float64{"idle": 3}, reject: true},
			{want: "SET 'idle' = \n"},
			{want: "SET 'idle' = \n"},
			{failed: true},
			{fields: map[string]float64{"idle": 0}, want: "SET 'idle' = 0\n"},
		} {
			reading, reject, failed = run.fields, run.reject, run.failed
			out.Reset()
			job.runOnce()
			const begin = "BEGIN 'test_job.workers_idle'\n"
			if run.want == "" {
				require.NotContains(t, out.String(), begin)
			} else {
				require.Equal(t, 1, bytes.Count(out.Bytes(), []byte(begin)))
				require.Contains(t, out.String(), begin+run.want+"END "+endAt(start.Add(time.Duration(i)*10*time.Second))+"\n")
			}
			time.Sleep(10 * time.Second)
		}
		require.True(t, rejected)
	})
}
