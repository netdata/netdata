// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sync/atomic"
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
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
	creator, ok := reg.Lookup("cachestat")
	require.True(t, ok)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	assert.Equal(t, 10, creator.UpdateEvery)
	assert.True(t, creator.Disabled)
	c, ok := creator.CreateV2().(*Collector)
	require.True(t, ok)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	c.UpdateEvery = 3
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
	require.NoError(t, yaml.Unmarshal([]byte("collect_pids: true\n"), c))
	require.True(t, c.CollectPIDs)
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3,"collect_pids":true}`), []byte("update_every: 3\ncollect_pids: true\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())

	c.UpdateEvery = -1
	require.ErrorContains(t, c.Init(t.Context()), "update_every must be positive")
}

func TestCachestatRejectsConfiguredVnode(t *testing.T) {
	c := New(pidpublish.New())
	// File discovery and DynCfg both apply the job YAML before calling Init.
	require.ErrorContains(t, yaml.Unmarshal([]byte("name: cachestat\nvnode: remote-node\n"), c), "collects only from the local host")
	require.NoError(t, yaml.Unmarshal([]byte("name: cachestat\n"), c))
	require.Equal(t, 10, c.UpdateEvery)
	require.NoError(t, yaml.Unmarshal([]byte("vnode: ''\nupdate_every: 2\n"), c))
	require.Equal(t, 2, c.UpdateEvery)
}

func TestManagedCachestat(t *testing.T) {
	reader := newControlledReader(t.Context())
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c := New(pidpublish.New())
	c.open = func(bool) (native.Reader, error) {
		t.Fatal("preflight attached page-cache probes")
		return nil, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, "cachestat", c, c.UpdateEvery)
	c.open = func(bool) (native.Reader, error) {
		close(acquiring)
		select {
		case <-acquired:
			return reader, nil
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
	}
	job.Start()
	ebpftest.Receive(t, acquiring)
	select {
	case <-job.Run.StartupDone():
		t.Fatal("job became ready before it acquired page-cache probes")
	default:
	}
	assert.Empty(t, job.Output)
	close(acquired)
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	// The shipped Go producer uses deltas from zero on its first sample,
	// then publishes ratios and cumulative totals over successful snapshots.
	initial := native.Snapshot{
		MarkPageAccessed:   100,
		MarkBufferDirty:    20,
		AddToPageCacheLru:  80,
		AccountPageDirtied: 10,
	}
	wire := job.Collect(reader.Reader, readResult{Snapshot: initial})
	chartIDs := assertChartDefinitions(t, wire)
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 12, "dirty": 20, "hit": 10, "miss": 70})
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	wire = job.Collect(reader.Reader, readResult{Snapshot: initial})
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 100, "dirty": 20, "hit": 10, "miss": 70})

	wire = job.Collect(reader.Reader, readResult{
		Snapshot: native.Snapshot{MarkPageAccessed: 10000},
		Err:      errors.New("page-cache map read failed"),
	})
	for _, id := range chartIDs {
		assert.NotContains(t, wire, fmt.Sprintf("BEGIN '%s'", id))
	}
	assert.Contains(t, wire, "SET 'failed' = 1")
	assert.Zero(t, reader.CloseCount())

	wire = job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{
		MarkPageAccessed:   130,
		MarkBufferDirty:    30,
		AddToPageCacheLru:  95,
		AccountPageDirtied: 20,
	}})
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 75, "dirty": 30, "hit": 25, "miss": 75})

	wire = job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{
		MarkPageAccessed:   140,
		MarkBufferDirty:    5,
		AddToPageCacheLru:  205,
		AccountPageDirtied: 15,
	}})
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 0, "dirty": 30, "hit": 25, "miss": 85})

	wire = job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{
		MarkPageAccessed:   160,
		MarkBufferDirty:    8,
		AddToPageCacheLru:  207,
		AccountPageDirtied: 18,
	}})
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 100, "dirty": 33, "hit": 42, "miss": 85})

	wire = job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{
		MarkPageAccessed:   5,
		MarkBufferDirty:    13,
		AddToPageCacheLru:  210,
		AccountPageDirtied: 18,
	}})
	assertChartSamples(t, wire, chartIDs, map[string]int{"ratio": 100, "dirty": 38, "hit": 42, "miss": 85})

	job.BeginCollection(reader.Reader)
	job.Run.Stop(nil)
	// Run can exit on cancellation while the outstanding native read still
	// owns its map. The managed job joins that collection before Cleanup.
	assert.Zero(t, reader.CloseCount())
	reader.Respond(readResult{Snapshot: native.Snapshot{MarkPageAccessed: 500}})
	ebpftest.Receive(t, job.Done)
	assert.Nil(t, job.Run.Failure())
	canceledOutput := ebpftest.Receive(t, job.Output)
	for _, id := range chartIDs {
		assert.NotContains(t, canceledOutput, fmt.Sprintf("BEGIN '%s'", id))
	}
	job.Cleanup()
	assert.EqualValues(t, 1, reader.CloseCount())

	replacement := New(pidpublish.New())
	nextReader := newControlledReader(t.Context())
	replacement.open = func(bool) (native.Reader, error) { return nextReader, nil }
	next := ebpftest.NewJob[native.Snapshot](t, "cachestat", replacement, replacement.UpdateEvery)
	next.Start()
	ebpftest.Receive(t, next.Run.StartupDone())
	require.NoError(t, next.Run.StartupErr())
	wire = next.Collect(nextReader.Reader, readResult{Snapshot: initial})
	assertChartSamples(t, wire, assertChartDefinitions(t, wire), map[string]int{"ratio": 12, "dirty": 20, "hit": 10, "miss": 70})
}

func TestManagedCachestatPIDReadFailureKeepsHostMetrics(t *testing.T) {
	reader := &failingPIDReader{controlledReader: newControlledReader(t.Context())}
	c := New(pidpublish.New())
	c.CollectPIDs = true
	c.open = func(pids bool) (native.Reader, error) {
		if !pids {
			return nil, errors.New("expected PID collection")
		}
		return reader, nil
	}
	job := ebpftest.NewJob[native.Snapshot](t, "cachestat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Run.StartupDone())
	require.NoError(t, job.Run.StartupErr())

	wire := job.Collect(reader.Reader, readResult{Snapshot: native.Snapshot{MarkPageAccessed: 20}})
	assertChartSamples(t, wire, assertChartDefinitions(t, wire), map[string]int{"ratio": 100, "dirty": 0, "hit": 20, "miss": 0})
	assert.EqualValues(t, 1, reader.pidReads.Load())
}

type failingPIDReader struct {
	*controlledReader
	pidReads atomic.Int32
}

func (r *failingPIDReader) ReadPIDs() ([]native.PIDSnapshot, error) {
	r.pidReads.Add(1)
	return nil, errors.New("incomplete PID map scan")
}

func TestManagedCachestatStartupFailure(t *testing.T) {
	c := New(pidpublish.New())
	attachErr := errors.New("attach failed after opening BPF object")
	c.open = func(bool) (native.Reader, error) { return nil, attachErr }
	job := ebpftest.NewJob[native.Snapshot](t, "cachestat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, job.Done)

	require.ErrorIs(t, job.Run.StartupErr(), attachErr)
	require.ErrorContains(t, job.Run.StartupErr(), "attach page cache probes")
	require.NotNil(t, job.Run.Failure())
	assert.False(t, job.Run.Failure().AfterReady())
	assert.Empty(t, job.Output)
}

func TestManagedCachestatCanceledDuringAttach(t *testing.T) {
	reader := newControlledReader(t.Context())
	acquiring, acquired := make(chan struct{}), make(chan struct{})
	c := New(pidpublish.New())
	c.open = func(bool) (native.Reader, error) {
		close(acquiring)
		select {
		case <-acquired:
			return reader, nil
		case <-t.Context().Done():
			return nil, t.Context().Err()
		}
	}
	job := ebpftest.NewJob[native.Snapshot](t, "cachestat", c, c.UpdateEvery)
	job.Start()
	ebpftest.Receive(t, acquiring)
	job.Run.Stop(nil)
	close(acquired)
	ebpftest.Receive(t, job.Done)

	require.ErrorIs(t, job.Run.StartupErr(), context.Canceled)
	assert.Nil(t, job.Run.Failure())
	job.Cleanup()
	assert.EqualValues(t, 1, reader.CloseCount())
	assert.Empty(t, job.Output)
}

// These wire expectations come from the shipped Go cachestat charts. Find IDs
// in the actual chart headers so the assertions allow framework-generated IDs.
func assertChartDefinitions(t *testing.T, wire string) map[string]string {
	t.Helper()
	definitions := map[string]struct {
		context   string
		unit      string
		priority  int
		algorithm string
	}{
		"ratio": {"mem.cachestat_ratio", "%", 21100, "absolute"},
		"dirty": {"mem.cachestat_dirties", "page/s", 21101, "incremental"},
		"hit":   {"mem.cachestat_hits", "hits/s", 21102, "incremental"},
		"miss":  {"mem.cachestat_misses", "misses/s", 21103, "incremental"},
	}
	ids := make(map[string]string, len(definitions))
	for dim, def := range definitions {
		header := regexp.MustCompile(fmt.Sprintf(
			`(?m)^CHART '([^']+)' '' '[^']+' '%s' 'page_cache' '%s' 'line' '%d' '10'[^\n]*\n(?:CLABEL[^\n]*\n)*DIMENSION '%s' '%s' '%s' '1' '1' 'type=int'$`,
			regexp.QuoteMeta(def.unit), regexp.QuoteMeta(def.context), def.priority, dim, dim, def.algorithm,
		))
		match := header.FindStringSubmatch(wire)
		require.Len(t, match, 2, "missing chart %s in %s", def.context, wire)
		ids[dim] = match[1]
	}
	return ids
}

func assertChartSamples(t *testing.T, wire string, ids map[string]string, want map[string]int) {
	t.Helper()
	for dim, value := range want {
		assert.Contains(t, wire, fmt.Sprintf("BEGIN '%s'\nSET '%s' = %d\nEND ", ids[dim], dim, value))
	}
}

type readResult = ebpftest.ReadResult[native.Snapshot]

type controlledReader struct {
	*ebpftest.Reader[native.Snapshot]
}

func newControlledReader(ctx context.Context) *controlledReader {
	return &controlledReader{Reader: ebpftest.NewReader[native.Snapshot](ctx)}
}

func (r *controlledReader) ReadPIDs() ([]native.PIDSnapshot, error) {
	panic("PID read on host-only job")
}
func (r *controlledReader) DeleteTID(uint32) error { panic("PID delete on host-only job") }
