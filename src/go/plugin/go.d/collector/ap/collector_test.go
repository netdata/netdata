// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package ap

import (
	"context"
	"errors"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	// Any root-owned binary passes the checks; the shell stands in for iw.
	shell, err := exec.LookPath("sh")
	require.NoError(t, err)
	shellFile, err := filepath.EvalSymlinks(shell)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		binaryPath  string
		wantBinPath string
		wantErr     bool
	}{
		"command name found in PATH": {binaryPath: "sh", wantBinPath: shellFile},
		"absolute path":              {binaryPath: shell, wantBinPath: shellFile},
		"empty path":                 {wantErr: true},
		"command name not in PATH":   {binaryPath: "iw!!!", wantErr: true},
		"missing file":               {binaryPath: filepath.Join(t.TempDir(), "iw"), wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Logger = logger.New()
			c.BinaryPath = tc.binaryPath

			err := c.Init(t.Context())
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, &unprivilegedIW{
				Logger:  c.Logger,
				binPath: tc.wantBinPath,
				timeout: c.Timeout.Duration(),
			}, c.iw)
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, dumps := range map[string]map[string][]byte{
		"no client":        nil,
		"client connected": {"wlp1s0": readFile(t, "testdata/station_dump.txt")},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.iw = &fakeIW{
				dev:   readFile(t, "testdata/iw_dev_ap.txt"),
				dumps: dumps,
			}
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	dump := readFile(t, "testdata/station_dump.txt")
	full := map[string]float64{
		"clients":    3,
		"rx_bytes":   101822,
		"tx_bytes":   9284,
		"rx_packets": 2670,
		"tx_packets": 51,
		"tx_retries": 1,
		"tx_failed":  1,
		"signal_avg": -50666,
		"rx_bitrate": 49400,
		"tx_bitrate": 43333, // One station reports an unknown transmit bitrate.
	}
	for name, test := range map[string]struct {
		dev   []byte
		ssid  string
		dumps map[string][]byte
		want  map[string]map[string]float64
	}{
		"two interfaces on one SSID": {
			dev:  readFile(t, "testdata/iw_dev_ap.txt"),
			ssid: "testing",
			dumps: map[string][]byte{
				"wlp1s0": dump,
				"wlp1s1": []byte("Station a\nrx bytes: 42\ntx packets: -\ntx bitrate: (unknown)\n"),
			},
			want: map[string]map[string]float64{
				"wlp1s0": full,
				"wlp1s1": {"clients": 1, "rx_bytes": 42, "tx_packets": 0},
			},
		},
		"spaces in SSID": {
			dev:   readFile(t, "testdata/iw_dev_ap_ssid_with_spaces.txt"),
			ssid:  "My AP 1",
			dumps: map[string][]byte{"wlp1s0": dump},
			want:  map[string]map[string]float64{"wlp1s0": full},
		},
		"no client": {
			dev:  []byte("Interface wlan0\nssid idle\ntype AP\n"),
			ssid: "idle",
			want: map[string]map[string]float64{
				"wlan0": {
					"clients":    0,
					"rx_bytes":   0,
					"tx_bytes":   0,
					"rx_packets": 0,
					"tx_packets": 0,
					"tx_retries": 0,
					"tx_failed":  0,
				},
			},
		},
		"no SSID and invalid readings": {
			dev:   []byte("Interface wlan0\ntype AP\n"),
			dumps: map[string][]byte{"wlan0": []byte("Station a\ntx bitrate: Inf\nrx bitrate: 1e307\nrx bytes: NaN\n")},
			want:  map[string]map[string]float64{"wlan0": {"clients": 1}},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.iw = &fakeIW{
				dev:   test.dev,
				dumps: test.dumps,
			}
			require.NoError(t, c.Check(t.Context()))
			plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			assert.Equal(t, test.want, readings(c))

			charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
			require.NoError(t, err)
			got := make(map[string][]string)
			for _, action := range plan.Actions {
				switch a := action.(type) {
				case chartengine.CreateChartAction:
					device := a.Labels["device"]
					assert.Equal(t, map[string]string{"device": device, "ssid": test.ssid}, a.Labels)
					got[device] = append(got[device], a.Meta.Context)
				case chartengine.CreateDimensionAction:
					isRate := strings.HasSuffix(a.ChartMeta.Units, "/s")
					assert.Equal(t, isRate, a.Algorithm == chartengine.AlgorithmIncremental, a.ChartID)
				}
			}
			contexts := slices.Collect(maps.Keys(charts))
			for device := range test.want {
				assert.ElementsMatch(t, contexts, got[device])
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

// readings returns the measured station fields per device, omitting gaps.
func readings(c *Collector, opts ...metrix.ReadOption) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	reader := c.MetricStore().Read(append(opts, metrix.ReadFlatten())...)
	reader.ForEachSeries(func(_ string, labels metrix.LabelView, value float64) {
		device, _ := labels.Get("device")
		field, _ := labels.Get("measure_field")
		if out[device] == nil {
			out[device] = make(map[string]float64)
		}
		if !math.IsNaN(value) {
			out[device][field] = value
		}
	})
	return out
}

func TestCollector_FailedPoll(t *testing.T) {
	dev := readFile(t, "testdata/iw_dev_ap.txt")
	for name, failure := range map[string]fakeIW{
		"managed only":          {dev: readFile(t, "testdata/iw_dev_managed.txt")},
		"unexpected output":     {dev: []byte("unexpected output")},
		"malformed interface":   {dev: []byte("Interface\n")},
		"device command failed": {devErr: errors.New("iw dev failed")},
		"second dump failed":    {dev: dev, failOnCall: 2},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.iw = &failure
			require.Error(t, c.Check(t.Context()))

			iw := &fakeIW{
				dev:   dev,
				dumps: map[string][]byte{"wlp1s0": readFile(t, "testdata/station_dump.txt")},
			}
			c.iw = iw
			engine := collecttest.NewChartEngine(t, c)
			collecttest.CollectPlan(t, c, engine)
			want := readings(c)
			before := c.MetricStore().Read().CollectMeta().LastSuccessSeq
			managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			cycle := managed.CycleController()

			failure.calls = 0
			c.iw = &failure
			cycle.BeginCycle()
			require.Error(t, c.Collect(t.Context()))
			cycle.AbortCycle()
			assert.Equal(t, before, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			assert.Empty(t, readings(c))
			assert.Equal(t, want, readings(c, metrix.ReadRaw()))

			c.iw = iw
			collecttest.CollectPlan(t, c, engine)
			assert.Equal(t, want, readings(c))
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	c := New()
	c.iw = &fakeIW{
		dev: readFile(t, "testdata/iw_dev_ap.txt"),
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_ChartLifecycle(t *testing.T) {
	c := New()
	iw := &fakeIW{
		dev:   readFile(t, "testdata/iw_dev_ap.txt"),
		dumps: map[string][]byte{"wlp1s0": readFile(t, "testdata/station_dump.txt")},
	}
	c.iw = iw
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// An AP without clients has the same charts as the busy one: zeros, and gaps for the averages.
	first := collecttest.CollectPlan(t, c, engine)
	activeZero, activeGaps := chartsWithoutClients(first, "wlp1s0")
	idleZero, idleGaps := chartsWithoutClients(first, "wlp1s1")
	active := slices.Concat(activeZero, activeGaps)
	idle := slices.Concat(idleZero, idleGaps)
	require.NotEmpty(t, activeZero)
	require.NotEmpty(t, activeGaps)
	require.Len(t, idle, len(active))
	checkUpdates(t, first, slices.Concat(active, idleZero), idleGaps, nil)

	// One AP disappears and the other loses its clients. Keep it through store expiry.
	iw.dev = []byte("Interface wlp1s0\nssid testing\ntype AP\n")
	dumps := iw.dumps
	iw.dumps = nil
	checkUpdates(t, collecttest.CollectPlan(t, c, engine), activeZero, activeGaps, idle)
	for range 12 {
		checkUpdates(t, collecttest.CollectPlan(t, c, engine), activeZero, activeGaps, nil)
	}
	iw.dumps = dumps
	checkUpdates(t, collecttest.CollectPlan(t, c, engine), active, nil, nil)

	// Changing the SSID replaces the chart instances on that same interface.
	iw.dev = readFile(t, "testdata/iw_dev_ap_ssid_with_spaces.txt")
	changed := collecttest.CollectPlan(t, c, engine)
	var renamed []string
	for _, action := range changed.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			assert.Equal(t, "My AP 1", a.Labels["ssid"])
			renamed = append(renamed, a.ChartID)
		}
	}
	require.Len(t, renamed, len(active))
	checkUpdates(t, changed, renamed, nil, active)
}

// chartsWithoutClients returns the charts a plan creates for a device, split by what they show while the AP has no
// clients: zeros (counts and totals) or gaps (signal and bitrate averages).
func chartsWithoutClients(plan chartengine.Plan, device string) (zero, gaps []string) {
	for _, action := range plan.Actions {
		a, ok := action.(chartengine.CreateChartAction)
		if !ok || a.Labels["device"] != device {
			continue
		}
		if a.Meta.Context == "ap.signal" || a.Meta.Context == "ap.bitrate" {
			gaps = append(gaps, a.ChartID)
		} else {
			zero = append(zero, a.ChartID)
		}
	}
	return zero, gaps
}

func checkUpdates(t *testing.T, plan chartengine.Plan, measured, gaps, removed []string) {
	t.Helper()
	var gotMeasured, gotGaps, gotRemoved []string
	for _, action := range plan.Actions {
		switch a := action.(type) {
		case chartengine.UpdateChartAction:
			require.NotEmpty(t, a.Values)
			for _, v := range a.Values {
				assert.Equal(t, a.Values[0].IsEmpty, v.IsEmpty, a.ChartID)
			}
			if a.Values[0].IsEmpty {
				gotGaps = append(gotGaps, a.ChartID)
			} else {
				gotMeasured = append(gotMeasured, a.ChartID)
			}
		case chartengine.RemoveChartAction:
			gotRemoved = append(gotRemoved, a.ChartID)
		}
	}
	assert.ElementsMatch(t, measured, gotMeasured)
	assert.ElementsMatch(t, gaps, gotGaps)
	assert.ElementsMatch(t, removed, gotRemoved)
}

type fakeIW struct {
	dev        []byte
	devErr     error
	dumps      map[string][]byte
	failOnCall int
	calls      int
}

func (iw *fakeIW) listInterfaces(ctx context.Context) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return iw.dev, iw.devErr
}

func (iw *fakeIW) stationDump(ctx context.Context, iface string) ([]byte, error) {
	iw.calls++
	if iw.calls == iw.failOnCall {
		return nil, errors.New("station dump failed")
	}
	return iw.dumps[iface], ctx.Err()
}
