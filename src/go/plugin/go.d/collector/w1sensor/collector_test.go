// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package w1sensor

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))

	c = New()
	c.SensorsPath = ""
	assert.EqualError(t, c.Init(t.Context()), "config validation: sensors_path is not set")
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, "testdata/devices")
	require.NoError(t, c.Check(t.Context()))

	assert.Equal(t, map[string]int64{
		"28-01204e9d2fa0": 124,
		"28-01204e9d2fa1": 299,
		"28-01204e9d2fa2": 107,
		"28-01204e9d2fa3": 229,
	}, newChartFollower(t, c).poll())
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

// The kernel lists the devices of a bus as symlinks.
func TestCollector_CollectSymlinkedSensors(t *testing.T) {
	devices, bus := t.TempDir(), t.TempDir()
	for _, id := range []string{"10-a", "22-b", "28-c", "3b-d", "42-e", "01-f", "w1_bus_master1"} {
		writeSensor(t, devices, id, "22500")
		require.NoError(t, os.Symlink(filepath.Join(devices, id), filepath.Join(bus, id)))
	}

	c := newTestCollector(t, bus)
	require.NoError(t, c.Check(t.Context()))

	assert.Equal(t, map[string]int64{
		"10-a": 225,
		"22-b": 225,
		"28-c": 225,
		"3b-d": 225,
		"42-e": 225,
	}, newChartFollower(t, c).poll())
}

func TestCollector_CollectSkipsEntriesWithoutReading(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "28-lab", "22500")
	require.NoError(t, os.Mkdir(filepath.Join(root, "28-directory"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "28-file"), nil, 0600))
	require.NoError(t, os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "28-link")))

	c := newTestCollector(t, root)
	require.NoError(t, c.Check(t.Context()))

	assert.Equal(t, map[string]int64{"28-lab": 225}, newChartFollower(t, c).poll())
}

func TestCollector_CollectSkipsUnreadableSensors(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "10-never", "bad")
	writeSensor(t, root, "28-fails", "20000")
	writeSensor(t, root, "28-lab", "22500")
	c := newTestCollector(t, root)
	var logs bytes.Buffer
	c.Logger = logger.NewWithWriter(&logs)
	charts := newChartFollower(t, c)

	require.NoError(t, c.Check(t.Context()))
	assert.Equal(t, map[string]int64{"28-fails": 200, "28-lab": 225}, charts.poll())

	writeSensor(t, root, "28-fails", "bad")
	assert.Equal(t, map[string]int64{"28-lab": 225}, charts.poll())

	writeSensor(t, root, "28-fails", "21000")
	assert.Equal(t, map[string]int64{"28-fails": 210, "28-lab": 225}, charts.poll())
	assert.Equal(t, []string{"28-fails", "28-lab"}, charts.sensors())

	assert.Equal(t, 1, strings.Count(logs.String(), "skipping sensors"), "the warning is limited: %s", logs.String())
	assert.Contains(t, logs.String(), "read sensor '10-never': invalid temperature in w1_slave: invalid syntax")
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	empty := filepath.Join(root, "empty")
	require.NoError(t, os.Mkdir(empty, 0700))
	failed := filepath.Join(root, "failed")
	writeSensor(t, failed, "28-bad", "bad")
	require.NoError(t, os.Mkdir(filepath.Join(failed, "42-empty"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(failed, "42-empty", "w1_slave"), nil, 0600))

	for name, tc := range map[string]struct {
		path    string
		wantErr string
	}{
		"missing directory": {
			path:    missing,
			wantErr: "find sensors: open " + missing + ": no such file or directory",
		},
		"no sensors": {
			path:    empty,
			wantErr: "no temperature sensors found in '" + empty + "'",
		},
		"no readable sensor": {
			path: failed,
			wantErr: "read sensor '28-bad': invalid temperature in w1_slave: invalid syntax; " +
				"read sensor '42-empty': no temperature in w1_slave",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.path)

			assert.EqualError(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.EqualError(t, err, tc.wantErr)
		})
	}
}

func TestCollector_MissingSensorsKeepTheirCharts(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "28-gone", "12345")
	writeSensor(t, root, "28-lab", "0")
	c := newTestCollector(t, root)
	charts := newChartFollower(t, c)

	// Seen only during detection.
	require.NoError(t, c.Check(t.Context()))
	removeSensor(t, root, "28-gone")
	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 20 {
		assert.Equal(t, map[string]int64{"28-lab": 0}, charts.poll())
		assert.Equal(t, []string{"28-gone", "28-lab"}, charts.sensors())
	}

	writeSensor(t, root, "28-gone", "-1856")
	assert.Equal(t, map[string]int64{"28-gone": -18, "28-lab": 0}, charts.poll())
	assert.Equal(t, []string{"28-gone", "28-lab"}, charts.sensors())
}

// Chart IDs cannot hold a dot, so these two names give the same one.
func TestCollector_SensorsWithOneChartIDKeepTheirDimensions(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "28-lab.1", "12345")
	writeSensor(t, root, "28-lab_1", "22500")
	c := newTestCollector(t, root)

	values := make(map[string]int64)
	for _, action := range collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c)).Actions {
		if update, ok := action.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				values[v.Name] = v.Int64
			}
		}
	}

	assert.Equal(t, map[string]int64{
		"w1sensor_28-lab.1_temperature": 123,
		"w1sensor_28-lab_1_temperature": 225,
	}, values)
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, "testdata/devices")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

// A reading takes most of a second, so a canceled job does not go through the remaining sensors.
func TestCollector_CanceledDuringScan(t *testing.T) {
	root := t.TempDir()
	writeSensor(t, root, "28-first", "22500")
	writeSensor(t, root, "28-second", "22500")
	c := newTestCollector(t, root)

	assert.ErrorIs(t, c.Check(&canceledAfterStart{Context: t.Context()}), context.Canceled)
}

// canceledAfterStart is a context that is canceled after its first check.
type canceledAfterStart struct {
	context.Context
	checked bool
}

func (c *canceledAfterStart) Err() error {
	if !c.checked {
		c.checked = true
		return nil
	}
	return context.Canceled
}

func newTestCollector(t *testing.T, path string) *Collector {
	t.Helper()
	c := New()
	c.SensorsPath = path
	require.NoError(t, c.Init(t.Context()))
	return c
}

// chartFollower follows the sensor charts across collections.
type chartFollower struct {
	t      *testing.T
	c      *Collector
	engine *chartengine.Engine
	charts map[string]string // sensor ID by chart ID
}

func newChartFollower(t *testing.T, c *Collector) *chartFollower {
	t.Helper()
	return &chartFollower{
		t:      t,
		c:      c,
		engine: collecttest.NewChartEngine(t, c),
		charts: make(map[string]string),
	}
}

func (f *chartFollower) sensors() []string {
	return slices.Sorted(maps.Values(f.charts))
}

// poll runs a collection and returns the charted values by sensor ID, without gaps.
func (f *chartFollower) poll() map[string]int64 {
	f.t.Helper()
	values := make(map[string]int64)
	for _, action := range collecttest.CollectPlan(f.t, f.c, f.engine).Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			id := a.Labels["sensor_id"]
			assert.Equal(f.t, map[string]string{"sensor_id": id}, a.Labels)
			assert.NotContains(f.t, f.charts, a.ChartID)
			f.charts[a.ChartID] = id
		case chartengine.RemoveChartAction, chartengine.RemoveDimensionAction:
			assert.Failf(f.t, "unexpected removal", "%+v", a)
		case chartengine.UpdateChartAction:
			for _, v := range a.Values {
				if !v.IsEmpty {
					values[f.charts[a.ChartID]] = v.Int64
				}
			}
		}
	}
	return values
}

func writeSensor(t *testing.T, root, id, temperature string) {
	t.Helper()
	dir := filepath.Join(root, id)
	require.NoError(t, os.MkdirAll(dir, 0700))
	data := "crc YES\nvalue t=" + temperature + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "w1_slave"), []byte(data), 0600))
}

func removeSensor(t *testing.T, root, id string) {
	t.Helper()
	require.NoError(t, os.RemoveAll(filepath.Join(root, id)))
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
