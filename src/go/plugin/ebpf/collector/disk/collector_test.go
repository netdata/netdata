// SPDX-License-Identifier: GPL-3.0-or-later

package disk

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/disk"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

const firstBoot = "39246cc2-d005-4e16-96c8-bdce49b42930"

func TestRegistration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg)
	creator, ok := reg.Lookup("disk")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{UpdateEvery: 10}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3}`), []byte("update_every: 3\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote\n"), c), "collects only from the local host")
	c.readBootID = func() (string, error) { return "", os.ErrPermission }
	require.ErrorIs(t, c.Run(t.Context(), func() { t.Fatal("job became ready") }), os.ErrPermission)
	c.readBootID = func() (string, error) { return firstBoot, nil }
	c.open = func() (probe.Reader, error) { return nil, errors.New("missing diskseq") }
	require.ErrorContains(t, c.Run(t.Context(), func() { t.Fatal("job became ready") }), "missing diskseq")
}

type testReader struct {
	snapshots  map[probe.Device]probe.Snapshot
	reads      int
	failOnRead int
	closed     bool
}

func (r *testReader) Read(id probe.Device) (probe.Snapshot, error) {
	r.reads++
	if r.reads == r.failOnRead {
		return probe.Snapshot{}, errors.New("map read failed")
	}
	s := r.snapshots[id]
	r.snapshots[id] = s
	return s, nil
}

func (r *testReader) Forget(id probe.Device) error { delete(r.snapshots, id); return nil }
func (r *testReader) Close()                       { r.closed = true }

func writeDisk(t *testing.T, root, name string, id probe.Device) {
	t.Helper()
	dir := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "mq"), 0700))
	data := fmt.Sprintf("MAJOR=%d\nMINOR=%d\nDEVNAME=%s\nDEVTYPE=disk\nDISKSEQ=%d\n", id.Major, id.Minor, name, id.Sequence)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "uevent"), []byte(data), 0600))
}

func TestHistogramAndDeviceLifetime(t *testing.T) {
	c := newCollector()
	c.path = t.TempDir()
	c.bootID = firstBoot
	r := &testReader{snapshots: make(map[probe.Device]probe.Snapshot)}
	c.reader = r
	t.Cleanup(func() { c.Cleanup(t.Context()); assert.True(t, r.closed) })
	first := probe.Device{Major: 8, Minor: 16, Sequence: 52}
	second := probe.Device{Major: 8, Minor: 32, Sequence: 53}
	writeDisk(t, c.path, "disk.a", first)
	writeDisk(t, c.path, "disk_a", second)
	require.NoError(t, os.Mkdir(filepath.Join(c.path, "bio-only"), 0700))

	collect := func() {
		t.Helper()
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
	}
	hist := func(name string, id probe.Device) (metrix.HistogramPoint, bool) {
		return c.MetricStore().Read().Histogram("io_request_latency_microseconds", metrix.Labels{
			"boot_id": firstBoot, "device": name, "device_number": fmt.Sprintf("%d:%d", id.Major, id.Minor), "diskseq": strconv.FormatUint(id.Sequence, 10),
		})
	}
	collect()
	require.Len(t, r.snapshots, 2)
	want := probe.Snapshot{SumNanoseconds: 8390000001}
	want.Buckets[0], want.Buckets[1], want.Buckets[23] = 2, 1, 1
	r.snapshots[first] = want
	collect()
	h, ok := hist("disk.a", first)
	require.True(t, ok)
	assert.Equal(t, 4.0, h.Count)
	assert.InDelta(t, 8390000.001, h.Sum, 1e-8)
	require.GreaterOrEqual(t, len(h.Buckets), 23)
	assert.Equal(t, metrix.BucketPoint{UpperBound: 2, CumulativeCount: 2}, h.Buckets[0])
	assert.Equal(t, metrix.BucketPoint{UpperBound: 4, CumulativeCount: 3}, h.Buckets[1])
	assert.Equal(t, metrix.BucketPoint{UpperBound: 8388608, CumulativeCount: 3}, h.Buckets[22])

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
	require.NoError(t, err)
	charts := make(map[string]string)
	updates := make(map[string]map[string]int64)
	for _, action := range attempt.Plan().Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			assert.Equal(t, "disk.io_request_latency", a.Meta.Context)
			assert.Equal(t, "requests/s", a.Meta.Units)
			assert.Equal(t, chartengine.ChartTypeHeatmap, a.Meta.Type)
			assert.Equal(t, 2095, a.Meta.Priority)
			charts[a.Labels["device"]] = a.ChartID
		case chartengine.CreateDimensionAction:
			assert.Equal(t, chartengine.AlgorithmIncremental, a.Algorithm)
		case chartengine.UpdateChartAction:
			counts := make(map[string]int64)
			for _, value := range a.Values {
				counts[value.Name] = value.Int64
			}
			updates[a.ChartID] = counts
		}
	}
	require.Len(t, charts, 2)
	assert.NotEqual(t, charts["disk.a"], charts["disk_a"])
	values := updates[charts["disk.a"]]
	require.Len(t, values, 24)
	assert.Equal(t, int64(2), values["2"])
	assert.Equal(t, int64(1), values["4"])
	assert.Equal(t, int64(1), values["+Inf"])
	idle, ok := hist("disk_a", second)
	require.True(t, ok)
	assert.Zero(t, idle.Count)

	// A failed sample retains its enrollment and can recover all measured requests.
	var warnings bytes.Buffer
	c.Logger = logger.NewWithWriter(&warnings)
	for id, s := range r.snapshots {
		s.Dropped = 5
		r.snapshots[id] = s
	}
	r.failOnRead = r.reads + 2
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "map read failed")
	require.Contains(t, warnings.String(), "missed the first dispatch of 5 completed disk requests")
	collect()
	h, ok = hist("disk.a", first)
	require.True(t, ok)
	assert.Equal(t, 4.0, h.Count)

	// Rebinding media can change DISKSEQ at the very same sysfs path and dev_t.
	replacement := first
	replacement.Sequence = 54
	writeDisk(t, c.path, "disk.a", replacement)
	collect()
	assert.NotContains(t, r.snapshots, first)
	_, ok = hist("disk.a", first)
	assert.False(t, ok)
	fresh, ok := hist("disk.a", replacement)
	require.True(t, ok)
	assert.Zero(t, fresh.Count)
	require.NoError(t, os.Rename(filepath.Join(c.path, "disk_a"), filepath.Join(t.TempDir(), "gone")))
	collect()
	assert.NotContains(t, r.snapshots, second)
}

func TestChartIdentityAcrossBoots(t *testing.T) {
	root := t.TempDir()
	writeDisk(t, root, "sda", probe.Device{Major: 8, Minor: 0, Sequence: 3})

	// Each job gets a fresh collector and chart engine, as after an Agent restart.
	chartID := func(bootID string) string {
		t.Helper()
		c := newCollector()
		c.path = root
		c.readBootID = func() (string, error) { return bootID, nil }
		c.open = func() (probe.Reader, error) {
			return &testReader{snapshots: make(map[probe.Device]probe.Snapshot)}, nil
		}
		defer c.Cleanup(t.Context())
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var id string
		err := c.Run(ctx, func() {
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			engine, err := chartengine.New()
			require.NoError(t, err)
			require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
			attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
			require.NoError(t, err)
			for _, action := range attempt.Plan().Actions {
				if chart, ok := action.(chartengine.CreateChartAction); ok {
					require.Empty(t, id)
					require.Equal(t, bootID, chart.Labels["boot_id"])
					id = chart.ChartID
				}
			}
			cancel()
		})
		require.ErrorIs(t, err, context.Canceled)
		require.NotEmpty(t, id)
		return id
	}

	id := chartID(firstBoot)
	assert.Equal(t, id, chartID(firstBoot), "job restart within the same boot")
	assert.NotEqual(t, id, chartID("f821fba5-c89a-44af-9406-d5e20eb48070"), "same disk sequence on another boot")
}

func TestDiscoveryRejectsAmbiguousIdentity(t *testing.T) {
	root := t.TempDir()
	id := probe.Device{Major: 8, Minor: 16, Sequence: 12}
	writeDisk(t, root, "old-name", id)
	writeDisk(t, root, "new-name", id)
	_, err := discover(root)
	require.ErrorContains(t, err, "disk sequence 12")
	for _, data := range []string{"MAJOR=8\nMINOR=1\n", "MAJOR=8\nMINOR=1\nDISKSEQ=0\n", "MAJOR=bad\nMINOR=1\nDISKSEQ=3\n"} {
		_, err := parseUevent(data)
		assert.Error(t, err)
	}
}
