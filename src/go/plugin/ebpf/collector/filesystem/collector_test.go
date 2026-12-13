// SPDX-License-Identifier: GPL-3.0-or-later

package filesystem

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	probe "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/filesystem"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg)
	creator, ok := reg.Lookup("filesystem")
	require.True(t, ok)
	assert.True(t, creator.Disabled)
	assert.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	c := creator.CreateV2().(*Collector)
	assert.Equal(t, Config{10, []string{"ext4", "xfs", "btrfs", "nfs", "zfs"}}, c.Configuration())
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":3,"filesystems":["btrfs","xfs"]}`), []byte("update_every: 3\nfilesystems: [btrfs, xfs]\n"))
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	for _, tc := range []struct{ config, reason string }{
		{"filesystems: []", "at least one"},
		{"filesystems: [ext4, ext4]", "duplicate"},
		{"filesystems: [nfs4]", "unsupported"},
	} {
		c := newCollector()
		require.NoError(t, yaml.Unmarshal([]byte(tc.config), c))
		require.ErrorContains(t, c.Init(t.Context()), tc.reason)
	}
	require.ErrorContains(t, yaml.Unmarshal([]byte("vnode: remote"), c), "collects only from the local host")
}

type fakeReader struct {
	live        map[string]int
	unavailable map[string]bool
	counts      [probe.Slots]probe.Snapshot
	readErr     error
	closed      bool
}

type closeFunc func()

func (f closeFunc) Close() { f() }

func (r *fakeReader) Attach(symbol string, slot int) (probe.Link, error) {
	if r.unavailable[symbol] {
		return nil, fmt.Errorf("%s: %w", symbol, probe.ErrUnavailable)
	}
	if _, ok := r.live[symbol]; ok {
		return nil, fmt.Errorf("%s already attached", symbol)
	}
	r.live[symbol] = slot
	return closeFunc(func() { delete(r.live, symbol) }), nil
}

func (r *fakeReader) Read(slot int) (probe.Snapshot, error) { return r.counts[slot], r.readErr }
func (r *fakeReader) Close()                                { r.closed = true }
func (r *fakeReader) complete(symbol string, bucket int) {
	if slot, ok := r.live[symbol]; ok {
		r.counts[slot].Buckets[bucket]++
	}
}

func mountInfo(t *testing.T, path string, types ...string) {
	t.Helper()
	var data strings.Builder
	for i, typ := range types {
		fmt.Fprintf(&data, "%d 1 0:42 / /mnt/%d rw shared:1 - %s device rw\n", i+2, i, typ)
	}
	require.NoError(t, os.WriteFile(path, []byte(data.String()), 0600))
}

func TestMountedMethodHeatmaps(t *testing.T) { synctest.Test(t, testMountedMethodHeatmaps) }

func testMountedMethodHeatmaps(t *testing.T) {
	c := newCollector()
	c.Filesystems = []string{"ext4", "nfs"}
	c.path = filepath.Join(t.TempDir(), "mountinfo")
	mountInfo(t, c.path, "overlay", "ext4", "ext4", "xfs", "nfs", "nfs4")
	r := &fakeReader{live: make(map[string]int), unavailable: map[string]bool{"nfs_getattr": true, "nfs4_file_open": true}}
	var warnings bytes.Buffer
	c.Logger = logger.NewWithWriter(&warnings)
	c.open = func() (probe.Reader, error) { return r, nil }
	defer func() {
		c.Cleanup(t.Context())
		assert.True(t, r.closed)
		assert.Empty(t, r.live)
	}()
	collect := func() {
		t.Helper()
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
	}
	hist := func(fs, op string) (metrix.HistogramPoint, bool) {
		return c.MetricStore().Read().Histogram(op+"_latency_microseconds", metrix.Labels{"filesystem": fs})
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	err := c.Run(ctx, func() {
		require.Len(t, r.live, 7)
		assert.Contains(t, warnings.String(), "nfs_getattr")
		r.complete("ext4_file_read_iter", 1)
		r.complete("nfs_file_open", 0)
		r.complete("nfs4_file_open", 23)
		collect()
		partial, ok := hist("nfs", "open")
		require.True(t, ok)
		assert.Equal(t, 1.0, partial.Count, "the traceable NFS open method stays visible")
		delete(r.unavailable, "nfs4_file_open")
		collect()
		assert.NotContains(t, r.live, "nfs4_file_open")
		time.Sleep(time.Minute)
		collect()
		r.complete("nfs4_file_open", 23)
		collect()

		engine, err := chartengine.New()
		require.NoError(t, err)
		require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
		require.NoError(t, err)
		charts := map[string]string{}
		values := map[string]map[string]int64{}
		for _, action := range attempt.Plan().Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				assert.Equal(t, "calls/s", a.Meta.Units)
				assert.Equal(t, chartengine.ChartTypeHeatmap, a.Meta.Type)
				charts[a.Labels["filesystem"]+"/"+a.Meta.Context] = a.ChartID
			case chartengine.CreateDimensionAction:
				assert.Equal(t, chartengine.AlgorithmIncremental, a.Algorithm)
			case chartengine.UpdateChartAction:
				v := map[string]int64{}
				for _, item := range a.Values {
					v[item.Name] = item.Int64
				}
				values[a.ChartID] = v
			}
		}
		require.Len(t, charts, 7)
		for _, key := range []string{"ext4/filesystem.read_latency", "ext4/filesystem.write_latency", "ext4/filesystem.open_latency",
			"ext4/filesystem.sync_latency", "nfs/filesystem.read_latency", "nfs/filesystem.write_latency", "nfs/filesystem.open_latency"} {
			require.Contains(t, charts, key)
			require.Len(t, values[charts[key]], 24)
		}
		assert.Equal(t, int64(1), values[charts["nfs/filesystem.open_latency"]]["2"])
		assert.Equal(t, int64(1), values[charts["nfs/filesystem.open_latency"]]["+Inf"])
		assert.Equal(t, int64(1), values[charts["ext4/filesystem.read_latency"]]["4"])

		// A failed inventory does not tear down working hooks. Discovery uses only
		// the presence of a type, even when multiple mounts share the same driver.
		require.NoError(t, os.WriteFile(c.path, []byte("broken line\n"), 0600))
		_, err = collecttest.CollectScalarSeries(c)
		require.ErrorContains(t, err, "mountinfo")
		require.Len(t, r.live, 8)
		mountInfo(t, c.path, "ext4", "nfs4")
		delete(r.unavailable, "nfs_getattr")
		time.Sleep(time.Minute)
		collect()
		assert.NotContains(t, r.live, "nfs_file_open")
		assert.Contains(t, r.live, "nfs4_file_open")
		r.complete("nfs_getattr", 0)
		collect()
		got, ok := hist("nfs", "getattr")
		require.True(t, ok)
		assert.Equal(t, 1.0, got.Count)
		mountInfo(t, c.path, "overlay")
		collect()
		assert.Empty(t, r.live)
		_, ok = hist("ext4", "read")
		assert.False(t, ok)
		r.complete("ext4_file_read_iter", 1)
		mountInfo(t, c.path, "ext4")
		collect()
		r.complete("ext4_file_read_iter", 1)
		collect()
		got, ok = hist("ext4", "read")
		require.True(t, ok)
		assert.Equal(t, 2.0, got.Count)
		cancel()
	})
	require.ErrorIs(t, err, context.Canceled)
}

func TestDiscoveryAndReadinessErrors(t *testing.T) {
	c := newCollector()
	c.path = filepath.Join(t.TempDir(), "mountinfo")
	data := "2 1 0:3 / / rw - overlay overlay lowerdir=" + strings.Repeat("x", 70000) + "\n3 1 0:4 / /nfs rw - nfs4 server:/ rw"
	require.NoError(t, os.WriteFile(c.path, []byte(data), 0600))
	got, err := mountedTypes(c.path)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"nfs4": true}, got)
	r := &fakeReader{live: map[string]int{}, readErr: errors.New("map read failed")}
	c.open = func() (probe.Reader, error) { return r, nil }
	err = c.Run(t.Context(), func() { t.Fatal("ready despite failed initial reader") })
	require.ErrorIs(t, err, r.readErr)
	c.Cleanup(t.Context())
	assert.Empty(t, r.live)
	assert.True(t, r.closed)
}
