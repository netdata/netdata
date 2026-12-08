// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"bytes"
	"context"
	"errors"
	"io"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, nil)
	creator, ok := reg.Lookup("dns")
	require.True(t, ok)
	require.True(t, creator.Disabled)
	require.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	require.Equal(t, 10, creator.UpdateEvery)
	c := creator.CreateV2().(*Collector)
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":10}`), []byte("update_every: 10\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	require.ErrorContains(t, yaml.Unmarshal([]byte("enabled: false\nvnode: remote\n"), c), "local host")
	for _, seconds := range []int{1, 10, 20} {
		c.UpdateEvery = seconds
		require.NoError(t, c.Init(t.Context()))
	}
	for _, seconds := range []int{-1, 0, 21} {
		c.UpdateEvery = seconds
		require.ErrorContains(t, c.Init(t.Context()), "between 1 and 20")
	}
}

func TestStockDNSWriterContentionIsRetryable(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, nil)
	creator, ok := reg.Lookup("dns")
	require.True(t, ok)
	c := creator.CreateV2().(*Collector)
	c.openReader = func() (packetReader, error) { return &testReader{}, nil }
	c.openWriter = func(int) (publisher, error) { return nil, syscall.EWOULDBLOCK }
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName: "ebpf-dev", Name: "dns", ModuleName: "dns", FullName: "dns",
		Module: c, Out: io.Discard, IsStock: true,
		UpdateEvery: creator.UpdateEvery, AutoDetectEvery: creator.AutoDetectionRetry,
	})
	t.Cleanup(job.Cleanup)
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	run := jobruntime.NewManagedRun(t.Context(), nil)
	job.StartManaged(run)

	require.ErrorIs(t, run.StartupErr(), syscall.EWOULDBLOCK)
	require.True(t, run.Failure().Retryable())
	require.Equal(t, 5, job.AutoDetectionEvery())
}

func TestManagedDNSPublication(t *testing.T) {
	synctest.Test(t, testManagedDNSPublication)
}

func testManagedDNSPublication(t *testing.T) {
	run := jobruntime.NewManagedRun(t.Context(), nil)
	rows := []native.Flow{{Domain: "example.test", QueryType: 1, Protocol: 17, IPVersion: 4}}
	reader := &testReader{ctx: run.Context(), failures: make(chan error, 1)}
	writer := &testWriter{snapshots: make(chan []native.Flow, 2)}
	c := New(nil)
	var out bytes.Buffer
	var opens, interval int
	c.openReader = func() (packetReader, error) { opens++; return reader, nil }
	c.openWriter = func(n int) (publisher, error) { interval = n; return writer, nil }
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName: "ebpf-dev", Name: "dns", ModuleName: "dns", FullName: "dns",
		Module: c, Out: &out, UpdateEvery: c.UpdateEvery,
	})
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	require.Zero(t, opens)
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.StartManaged(run)
	}()
	t.Cleanup(func() {
		run.Stop(nil)
		ebpftest.Receive(t, done)
		job.Cleanup()
		require.Equal(t, 1, reader.closes)
		require.Equal(t, 1, writer.closes)
	})
	ebpftest.Receive(t, run.StartupDone())
	require.NoError(t, run.StartupErr())
	require.Equal(t, 10, interval)
	require.Empty(t, ebpftest.Receive(t, writer.snapshots))
	// Tick is nonblocking. Wait until StartManaged is listening for it.
	synctest.Wait()
	job.Tick(10)
	require.Empty(t, ebpftest.Receive(t, writer.snapshots))
	synctest.Wait()
	assertDNSChartTopology(t, c)
	require.Contains(t, out.String(), "BEGIN 'dns.dns_questions'")
	idle := c.MetricStore().Read(metrix.ReadFlatten())
	idle.ForEachSeries(func(name string, _ metrix.LabelView, value metrix.SampleValue) {
		require.Zero(t, value, name)
	})

	// The source reports cumulative totals independently of the live rows.
	stats := native.Stats{Questions: 30, Expirations: 7, PendingSkips: 2, SocketDrops: 11, ReassemblyDiscards: 13}
	stats.Replies = [6]uint64{
		native.RCodeSuccess: 1, native.RCodeNameError: 2, native.RCodeServerFailure: 3,
		native.RCodeRefused: 4, native.RCodeOther: 5, native.RCodeUnknown: 6,
	}
	stats.LatencyBuckets[0], stats.LatencyBuckets[1], stats.LatencyBuckets[4] = 1, 2, 18
	stats.LatencySumNanoseconds = 403000
	reader.sample = native.Snapshot{Flows: rows, Stats: stats}
	out.Reset()
	job.Tick(20)
	require.Equal(t, rows, ebpftest.Receive(t, writer.snapshots))
	synctest.Wait()
	require.Contains(t, out.String(), "SET 'observed' = 30")
	require.NotContains(t, out.String(), "CHART 'dns.dns_")
	assertDNSDeltas(t, c, stats)
	point, ok := c.MetricStore().Read().Histogram("reply_latency_microseconds", nil)
	require.True(t, ok)
	require.EqualValues(t, 21, point.Count)
	require.EqualValues(t, 403, point.Sum)

	// A later snapshot may contain different live rows without any new events.
	reader.sample.Flows = []native.Flow{{Domain: "other.example.test", QueryType: 28, Protocol: 6, IPVersion: 6}}
	out.Reset()
	job.Tick(30)
	require.Equal(t, reader.sample.Flows, ebpftest.Receive(t, writer.snapshots))
	synctest.Wait()
	require.Contains(t, out.String(), "SET 'observed' = 30")
	require.NotContains(t, out.String(), "CHART 'dns.dns_")
	assertDNSDeltas(t, c, native.Stats{})

	out.Reset()
	// A stalled live viewer cannot prevent publishing valid node measurements.
	writer.err = syscall.ETIMEDOUT
	reader.sample.Stats.Questions++
	job.Tick(40)
	synctest.Wait()
	require.Empty(t, writer.snapshots)
	require.Contains(t, out.String(), "SET 'observed' = 31")
	require.NotContains(t, out.String(), "SET 'failed' = 1")

	out.Reset()
	writer.err = syscall.ENOSPC
	job.Tick(50)
	synctest.Wait()
	require.Empty(t, writer.snapshots)
	require.Contains(t, out.String(), "SET 'observed' = 31")

	out.Reset()
	writer.err = nil
	job.Tick(60)
	require.Equal(t, reader.sample.Flows, ebpftest.Receive(t, writer.snapshots))
	synctest.Wait()
	require.Contains(t, out.String(), "SET 'observed' = 31")

	out.Reset()
	reader.snapshotErr = errors.New("packet statistics unavailable")
	job.Tick(70)
	synctest.Wait()
	require.Empty(t, writer.snapshots)
	require.NotContains(t, out.String(), "BEGIN 'dns.dns_")
	require.Contains(t, out.String(), "SET 'failed' = 1")
	reader.failures <- errors.New("packet interface closed")
	ebpftest.Receive(t, done)
	require.ErrorContains(t, run.Failure(), "packet interface closed")
}

func assertDNSChartTopology(t *testing.T, c *Collector) {
	t.Helper()
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
	require.NoError(t, err)
	defer attempt.Abort()

	// The measurement contract separates each loss source by what it counts.
	var units []string
	var heatmaps, dimensions int
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			require.Empty(t, a.Labels)
			units = append(units, a.Meta.Units)
			if a.Meta.Type == chartengine.ChartTypeHeatmap {
				require.Equal(t, "replies/s", a.Meta.Units)
				heatmaps++
			}
		case chartengine.CreateDimensionAction:
			require.Equal(t, chartengine.AlgorithmIncremental, a.Algorithm)
			dimensions++
		}
	}
	require.ElementsMatch(t, []string{"questions/s", "replies/s", "expirations/s", "replies/s", "questions/s", "packets/s", "discards/s"}, units)
	require.Equal(t, 1, heatmaps)
	require.Equal(t, 35, dimensions) // 24 time bands, 6 response classes, and 5 scalar rates.
}

func assertDNSDeltas(t *testing.T, c *Collector, stats native.Stats) {
	t.Helper()
	read := c.MetricStore().Read(metrix.ReadFlatten())
	requireDelta := func(name string, labels metrix.Labels, want uint64) {
		t.Helper()
		value, ok := read.Delta(name, labels)
		require.True(t, ok, "%s %v", name, labels)
		require.EqualValues(t, want, value, "%s %v", name, labels)
	}
	requireDelta("questions", nil, stats.Questions)
	requireDelta("expirations", nil, stats.Expirations)
	requireDelta("pending_skips", nil, stats.PendingSkips)
	requireDelta("socket_drops", nil, stats.SocketDrops)
	requireDelta("reassembly_discards", nil, stats.ReassemblyDiscards)
	for index, code := range map[int]string{
		native.RCodeSuccess: "NOERROR", native.RCodeNameError: "NXDOMAIN", native.RCodeServerFailure: "SERVFAIL",
		native.RCodeRefused: "REFUSED", native.RCodeOther: "other", native.RCodeUnknown: "unknown",
	} {
		requireDelta("replies", metrix.Labels{"rcode": code}, stats.Replies[index])
	}
	for upper, count := range map[string]uint64{
		"2": stats.LatencyBuckets[0], "4": stats.LatencyBuckets[1], "8": stats.LatencyBuckets[2],
		"32": stats.LatencyBuckets[4], "+Inf": stats.LatencyBuckets[len(stats.LatencyBuckets)-1],
	} {
		requireDelta("reply_latency_microseconds_bucket", metrix.Labels{"le": upper}, count)
	}
}

func TestInitialPublishFailure(t *testing.T) {
	c := New(nil)
	reader := &testReader{}
	writer := &testWriter{err: errors.New("semaphore unavailable")}
	c.openReader = func() (packetReader, error) { return reader, nil }
	c.openWriter = func(int) (publisher, error) { return writer, nil }
	err := c.Run(t.Context(), func() { t.Fatal("job announced readiness after a failed initial publication") })
	require.ErrorContains(t, err, "semaphore unavailable")
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	require.Equal(t, 1, reader.closes)
	require.Equal(t, 1, writer.closes)
}

type testReader struct {
	ctx         context.Context
	sample      native.Snapshot
	snapshotErr error
	failures    chan error
	closes      int
}

func (r *testReader) SetHistorySink(func(native.Event), func(native.HistoryCheckpoint)) {}

func (r *testReader) Pump() error {
	select {
	case err := <-r.failures:
		return err
	case <-r.ctx.Done():
		return nil
	}
}
func (r *testReader) Snapshot() (native.Snapshot, error) { return r.sample, r.snapshotErr }
func (r *testReader) Close()                             { r.closes++ }

type testWriter struct {
	snapshots chan []native.Flow
	err       error
	closes    int
}

func (w *testWriter) Publish(rows []native.Flow) error {
	if w.err == nil {
		w.snapshots <- rows
	}
	return w.err
}
func (w *testWriter) Close() { w.closes++ }
