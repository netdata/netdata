// SPDX-License-Identifier: GPL-3.0-or-later

package dcstat

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dcstat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/taskidentity"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/pidpublish"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg, pidpublish.New())
	creator, ok := reg.Lookup("dcstat")
	require.True(t, ok)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	assert.Equal(t, 10, creator.UpdateEvery)
	assert.True(t, creator.Disabled)

	c, ok := creator.CreateV2().(*Collector)
	require.True(t, ok)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	require.ErrorContains(t, yaml.Unmarshal([]byte("name: dcstat\ndisabled: true\nvnode: remote\n"), c),
		"collects only from the local host")
	require.NoError(t, yaml.Unmarshal([]byte("vnode: ''\n"), c))
	assert.Equal(t, Config{UpdateEvery: 3}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c,
		[]byte(`{"update_every":3,"collect_pids":true}`), []byte("update_every: 3\ncollect_pids: true\n"))

	c.UpdateEvery = 0
	assert.ErrorContains(t, c.Init(t.Context()), "update_every must be positive")
}

func TestManagedDCStat(t *testing.T) {
	c := New(pidpublish.New())
	c.open = func(bool) (native.Reader, error) {
		t.Fatal("preflight attached directory cache probes")
		return nil, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, "dcstat", c, c.UpdateEvery)
	reader := ebpftest.NewReader[native.Snapshot](t.Context())
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c.open = func(collectPIDs bool) (native.Reader, error) {
		assert.False(t, collectPIDs)
		return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
	}
	job.Start()
	ebpftest.Receive(t, acquiring)
	select {
	case <-job.Run.StartupDone():
		t.Fatal("job became ready before it attached directory cache probes")
	default:
	}
	assert.Empty(t, job.Output)
	close(acquired)
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	// The shipped Go dcstat producer calculates its first count deltas from
	// zero, truncates the lifetime ratio, and independently clamps resets.
	initial := native.Snapshot{LookupCounters: native.LookupCounters{Reference: 90, Slow: 20, Miss: 8}}
	wire := job.Collect(reader, readResult{Snapshot: initial})
	ratioID, referenceID := assertChartDefinitions(t, wire)
	assert.NotContains(t, wire, "dcstat_pid_ring_drops", "host-only mode has no ring")
	assertChartSamples(t, wire, ratioID, referenceID, 91, 90, 20, 8)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	wire = job.Collect(reader, readResult{Snapshot: initial})
	assertChartSamples(t, wire, ratioID, referenceID, 91, 0, 0, 0)

	wire = job.Collect(reader, readResult{
		Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 96, Slow: 21, Miss: 9}},
		Err:      errors.New("incomplete directory cache snapshot"),
	})
	assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", ratioID))
	assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", referenceID))
	assert.Contains(t, wire, "SET 'failed' = 1")
	assert.Zero(t, reader.CloseCount())

	wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 100, Slow: 22, Miss: 10}}})
	assertChartSamples(t, wire, ratioID, referenceID, 90, 10, 2, 2)

	wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 8, Slow: 29, Miss: 11}}})
	assertChartSamples(t, wire, ratioID, referenceID, 0, 0, 7, 1)

	wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 16, Slow: 30, Miss: 12}}})
	assertChartSamples(t, wire, ratioID, referenceID, 25, 8, 1, 1)

	wire = job.Collect(reader, readResult{})
	assertChartSamples(t, wire, ratioID, referenceID, 0, 0, 0, 0)

	wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 100, Slow: 71, Miss: 71}}})
	assertChartSamples(t, wire, ratioID, referenceID, 29, 100, 71, 71)

	job.BeginCollection(reader)
	job.Run.Stop(nil)
	assert.Zero(t, reader.CloseCount(), "the in-flight map read still owns the reader")
	reader.Respond(readResult{Snapshot: initial})
	ebpftest.Receive(t, job.Done)
	assert.Nil(t, job.Run.Failure())
	wire = ebpftest.Receive(t, job.Output)
	assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", ratioID))
	assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", referenceID))
	assert.Zero(t, reader.CloseCount())
	job.Cleanup()
	c.Cleanup(t.Context())
	assert.EqualValues(t, 1, reader.CloseCount())
}

func TestManagedDCStatRingDrops(t *testing.T) {
	output := &testPIDOutput{publish: func([]pidshm.DCStatRow) error { return nil }}
	job, reader := newPIDJob(t, output, func(ctx context.Context, _ func([]native.PIDEvent)) error {
		<-ctx.Done()
		return ctx.Err()
	})

	wire := job.Collect(reader, readResult{})
	chart := regexp.MustCompile(`(?m)^CHART '([^']+)' [^\n]*'events/s' 'directory_cache' 'ebpf\.dcstat_pid_ring_drops' [^\n]*$`).FindStringSubmatch(wire)
	require.Len(t, chart, 2, wire)
	assert.Contains(t, wire, "DIMENSION 'dropped' 'dropped' 'incremental' '1' '1'")
	sample := fmt.Sprintf("BEGIN '%s'\nSET 'dropped' = ", chart[1])
	assert.Contains(t, wire, sample+"0\n")

	wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{RingDrops: 17}})
	assert.Contains(t, wire, sample+"17\n")
	wire = job.Collect(reader, readResult{Err: errors.New("incomplete map read")})
	assert.NotContains(t, wire, sample)
	for _, total := range []int{29, 29} {
		wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{RingDrops: uint64(total)}})
		assert.Contains(t, wire, fmt.Sprintf("%s%d\n", sample, total))
	}
}

func TestManagedDCStatStartupFailure(t *testing.T) {
	c := New(pidpublish.New())
	attachErr := errors.New("attach failed after opening BPF object")
	c.open = func(bool) (native.Reader, error) { return nil, attachErr }
	job := ebpftest.NewJob[native.Snapshot](t, "dcstat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Done)

	require.ErrorIs(t, job.Run.StartupErr(), attachErr)
	require.ErrorContains(t, job.Run.StartupErr(), "attach directory cache probes")
	require.NotNil(t, job.Run.Failure())
	assert.False(t, job.Run.Failure().AfterReady())
	assert.Empty(t, job.Output)
}

func TestManagedDCStatCanceledDuringAttach(t *testing.T) {
	c := New(pidpublish.New())
	reader := ebpftest.NewReader[native.Snapshot](t.Context())
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c.open = func(bool) (native.Reader, error) {
		return ebpftest.WaitForAttach(t.Context(), reader, acquiring, acquired)
	}
	job := ebpftest.NewJob[native.Snapshot](t, "dcstat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, acquiring)
	job.Run.Stop(nil)
	close(acquired)
	ebpftest.Receive(t, job.Done)

	require.ErrorIs(t, job.Run.StartupErr(), context.Canceled)
	assert.Nil(t, job.Run.Failure())
	assert.EqualValues(t, 1, reader.CloseCount())
	assert.Empty(t, job.Output)
}

func TestManagedDCStatCollectsHostWithBusyPIDReader(t *testing.T) {
	busy, stopped := make(chan struct{}), make(chan struct{})
	var publishes, closes atomic.Int32
	output := &testPIDOutput{
		publish: func(rows []pidshm.DCStatRow) error {
			if assert.Len(t, rows, 1) {
				assert.EqualValues(t, 7, rows[0].PID)
			}
			publishes.Add(1)
			return errors.New("publication rejected")
		},
		close: func() { closes.Add(1) },
	}
	job, reader := newPIDJob(t, output, func(ctx context.Context, consume func([]native.PIDEvent)) error {
		defer close(stopped)
		batch := []native.PIDEvent{{TGID: 7, Time: 101, Action: native.PIDSlowMiss}}
		consume(batch)
		close(busy)
		for ctx.Err() == nil {
			consume(batch)
		}
		return ctx.Err()
	})
	ebpftest.Receive(t, busy)
	wire := job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 20, Slow: 4, Miss: 2}}})
	ratioID, referenceID := assertChartDefinitions(t, wire)
	assertChartSamples(t, wire, ratioID, referenceID, 90, 20, 4, 2)
	assert.EqualValues(t, 1, publishes.Load())

	wire = job.Collect(reader, readResult{Err: errors.New("global map read failed")})
	assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", ratioID))
	assert.EqualValues(t, 2, publishes.Load(), "PID publication continues after a failed host read")

	job.Run.Stop(nil)
	ebpftest.Receive(t, job.Done)
	ebpftest.Receive(t, stopped)
	assert.Zero(t, reader.CloseCount())
	job.Cleanup()
	assert.EqualValues(t, 1, reader.CloseCount())
	assert.EqualValues(t, 1, closes.Load())
	assert.Nil(t, job.Run.Failure())
}

func TestManagedDCStatWithdrawsFailedPIDGenerationAndKeepsHost(t *testing.T) {
	breakRing, closed := make(chan struct{}), make(chan struct{})
	var publishes, closes atomic.Int32
	output := &testPIDOutput{
		publish: func([]pidshm.DCStatRow) error {
			publishes.Add(1)
			return nil
		},
		close: func() {
			if closes.Add(1) == 1 {
				close(closed)
			}
		},
	}
	job, reader := newPIDJob(t, output, func(ctx context.Context, _ func([]native.PIDEvent)) error {
		select {
		case <-breakRing:
			return errors.New("ring reader failed")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	wire := job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 20, Miss: 2}}})
	ratioID, referenceID := assertChartDefinitions(t, wire)
	assert.EqualValues(t, 1, publishes.Load())

	close(breakRing)
	ebpftest.Receive(t, closed)
	wire = job.Collect(reader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 25, Miss: 2}}})
	assertChartSamples(t, wire, ratioID, referenceID, 92, 5, 0, 0)
	assert.EqualValues(t, 1, publishes.Load())
	assert.Zero(t, reader.CloseCount())
	assert.Nil(t, job.Run.Failure())
	job.Cleanup()
	assert.EqualValues(t, 1, closes.Load())
	assert.EqualValues(t, 1, reader.CloseCount())

	replacement := &testPIDOutput{publish: func([]pidshm.DCStatRow) error {
		publishes.Add(1)
		return nil
	}}
	next, nextReader := newPIDJob(t, replacement, func(ctx context.Context, _ func([]native.PIDEvent)) error {
		<-ctx.Done()
		return ctx.Err()
	})
	wire = next.Collect(nextReader, readResult{Snapshot: native.Snapshot{LookupCounters: native.LookupCounters{Reference: 25, Miss: 2}}})
	ratioID, referenceID = assertChartDefinitions(t, wire)
	assertChartSamples(t, wire, ratioID, referenceID, 92, 25, 0, 2)
	assert.EqualValues(t, 2, publishes.Load(), "the new job acquired a fresh PID publication generation")
}

type controlledPIDReader struct {
	*ebpftest.Reader[native.Snapshot]
	drain func(context.Context, func([]native.PIDEvent)) error
}

func (r *controlledPIDReader) RunPIDs(ctx context.Context, consume func([]native.PIDEvent)) error {
	return r.drain(ctx, consume)
}

func newPIDJob(t *testing.T, output pidOutput, drain func(context.Context, func([]native.PIDEvent)) error) (
	*ebpftest.Job[native.Snapshot], *ebpftest.Reader[native.Snapshot],
) {
	t.Helper()
	c := New(pidpublish.New())
	c.CollectPIDs = true
	reader := &controlledPIDReader{Reader: ebpftest.NewReader[native.Snapshot](t.Context()), drain: drain}
	c.open = func(pids bool) (native.Reader, error) {
		assert.True(t, pids)
		return reader, nil
	}
	c.startPIDs = func(updateEvery int) (pidOutput, error) {
		assert.Equal(t, c.UpdateEvery, updateEvery)
		return output, nil
	}
	c.pidSources = pidtracker.Sources{
		Task:            func(uint32) taskidentity.Stat { return taskidentity.Stat{Start: 1, Present: true} },
		PublicationTime: func() (uint64, error) { return 100, nil },
		EventTime:       func() (uint64, error) { return 100, nil },
	}
	job := ebpftest.NewJob[native.Snapshot](t, "dcstat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())
	return job, reader.Reader
}

func assertChartDefinitions(t *testing.T, wire string) (ratioID, referenceID string) {
	t.Helper()
	find := func(context, units string, priority int, dimensions ...string) string {
		t.Helper()
		pattern := fmt.Sprintf(
			`(?m)^CHART '([^']+)' '' '[^']+' '%s' 'directory_cache' '%s' 'line' '%d' '10'[^\n]*\n(?:CLABEL[^\n]*\n)*`,
			regexp.QuoteMeta(units), regexp.QuoteMeta(context), priority,
		)
		for _, dim := range dimensions {
			pattern += fmt.Sprintf("DIMENSION '%s' '%s' 'absolute' '1' '1' 'type=int'\n", dim, dim)
		}
		match := regexp.MustCompile(pattern).FindStringSubmatch(wire)
		require.Len(t, match, 2, "missing chart %s in %s", context, wire)
		return match[1]
	}
	return find("filesystem.dc_hit_ratio", "%", 21200, "ratio"),
		find("filesystem.dc_reference", "files", 21201, "reference", "slow", "miss")
}

func assertChartSamples(t *testing.T, wire, ratioID, referenceID string, ratio, reference, slow, miss int) {
	t.Helper()
	assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET 'ratio' = %d\nEND ", ratioID, ratio))
	assert.Contains(t, wire, fmt.Sprintf(
		"BEGIN '%s'\nSET 'reference' = %d\nSET 'slow' = %d\nSET 'miss' = %d\nEND ", referenceID, reference, slow, miss,
	))
}

type readResult = ebpftest.ReadResult[native.Snapshot]
