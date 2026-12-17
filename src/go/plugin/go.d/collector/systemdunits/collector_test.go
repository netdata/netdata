// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package systemdunits

import (
	"context"
	"os"
	"path"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/coreos/go-systemd/v22/dbus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	dataConfigJSON, _ = os.ReadFile("testdata/config.json")
	dataConfigYAML, _ = os.ReadFile("testdata/config.yaml")
)

func Test_testDataIsValid(t *testing.T) {
	for name, data := range map[string][]byte{
		"dataConfigJSON": dataConfigJSON,
		"dataConfigYAML": dataConfigYAML,
	} {
		require.NotEmpty(t, data, name)
	}
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataConfigJSON, dataConfigYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		include []string
		wantErr bool
	}{
		"default patterns": {include: New().Include},
		"no patterns":      {include: []string{}, wantErr: true},
		"invalid pattern":  {include: []string{"ssh[.service"}, wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Include = test.include

			err := c.Init(t.Context())

			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		version          int
		include          string
		collectUnitFiles bool
		wantErr          string
	}{
		"units match":                  {version: 257, include: "*.service"},
		"only unit files match":        {version: 257, include: "*.timer", collectUnitFiles: true},
		"only unit files match on 230": {version: 230, include: "*.timer", collectUnitFiles: true},
		"nothing matches":              {version: 257, include: "*.timer", wantErr: "no matching units or unit files"},
		"units match on old systemd":   {version: 229, include: "*.service"},
		"no unit files on old systemd": {
			version:          229,
			include:          "*.timer",
			collectUnitFiles: true,
			wantErr:          "no matching units or unit files",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &fakeSystemd{
				version:   test.version,
				units:     []dbus.UnitStatus{loadedUnit("ssh.service", "active")},
				unitFiles: []dbus.UnitFile{installedUnitFile("ssh.service", "enabled")},
			})
			c.Include = []string{test.include}
			c.CollectUnitFiles = test.collectUnitFiles
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())

			if test.wantErr != "" {
				assert.EqualError(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		systemd fakeSystemd
		config  func(*Config)
		want    map[string]string
	}{
		"default config": {
			systemd: fakeSystemd{
				version: 257,
				units: []dbus.UnitStatus{
					loadedUnit("ssh.service", "active"),
					loadedUnit("ssh.socket", "active"),
				},
				unitFiles: []dbus.UnitFile{
					installedUnitFile("ssh.service", "enabled"),
				},
			},
			want: map[string]string{
				"ssh.service": "active",
			},
		},
		"all unit types": {
			systemd: fakeSystemd{
				version: 257,
				units: []dbus.UnitStatus{
					loadedUnit("a.service", "active"),
					loadedUnit("a.socket", "inactive"),
					loadedUnit("a.target", "activating"),
					loadedUnit("a.path", "deactivating"),
					loadedUnit("a.device", "failed"),
					loadedUnit("a.mount", "active"),
					loadedUnit("a.automount", "active"),
					loadedUnit("a.swap", "active"),
					loadedUnit("a.timer", "active"),
					loadedUnit("a.scope", "active"),
					loadedUnit("a.slice", "active"),
				},
			},
			config: func(c *Config) { c.Include = []string{"*"} },
			want: map[string]string{
				"a.service":   "active",
				"a.socket":    "inactive",
				"a.target":    "activating",
				"a.path":      "deactivating",
				"a.device":    "failed",
				"a.mount":     "active",
				"a.automount": "active",
				"a.swap":      "active",
				"a.timer":     "active",
				"a.scope":     "active",
				"a.slice":     "active",
			},
		},
		"units that are not loaded": {
			systemd: fakeSystemd{
				version: 257,
				units: []dbus.UnitStatus{
					{Name: "httpd.service", LoadState: "not-found", ActiveState: "inactive"},
					{Name: "x11.service", LoadState: "masked", ActiveState: "inactive"},
					loadedUnit("ssh.service", "active"),
				},
			},
			want: map[string]string{
				"ssh.service": "active",
			},
		},
		"escaped and dotted names": {
			systemd: fakeSystemd{
				version: 257,
				units: []dbus.UnitStatus{
					loadedUnit(`dev-disk-by\x2duuid-DE44\x2dCEE0.device`, "active"),
					loadedUnit("org.cups.cupsd.path", "active"),
				},
				unitFiles: []dbus.UnitFile{
					installedUnitFile(`system-systemd\x2dfsck.slice`, "static"),
				},
			},
			config: func(c *Config) {
				c.Include = []string{"*"}
				c.CollectUnitFiles = true
				c.IncludeUnitFiles = []string{"*"}
			},
			want: map[string]string{
				"dev-disk-by-uuid-DE44-CEE0.device":   "active",
				"org.cups.cupsd.path":                 "active",
				"unit file system-systemd-fsck.slice": "static",
			},
		},
		"transient units skipped": {
			systemd: fakeSystemd{
				version: 257,
				units: []dbus.UnitStatus{
					loadedUnit("ssh.service", "active"),
					loadedUnit(`systemd-fsck@dev-disk-by\x2duuid-DE44.service`, "active"),
					loadedUnit("run-u42.service", "active"),
					loadedUnit(`my\x2djob.service`, "active"),
				},
				transient: []string{"run-u42.service", `my\x2djob.service`},
			},
			config: func(c *Config) { c.SkipTransient = true },
			want: map[string]string{
				"ssh.service": "active",
				"systemd-fsck@dev-disk-by-uuid-DE44.service": "active",
			},
		},
		"unit states without a dimension": {
			systemd: fakeSystemd{
				version: 257,
				units: []dbus.UnitStatus{
					loadedUnit("a.service", "reloading"),
					loadedUnit("b.service", "refreshing"),
					loadedUnit("c.service", "maintenance"),
					loadedUnit("d.service", "new-state"),
				},
			},
			want: map[string]string{
				"a.service": "active",
				"b.service": "active",
				"c.service": "inactive",
				"d.service": "none",
			},
		},
		"all unit file states": {
			systemd: fakeSystemd{
				version: 257,
				unitFiles: []dbus.UnitFile{
					installedUnitFile("a.service", "enabled"),
					installedUnitFile("b.service", "enabled-runtime"),
					installedUnitFile("c.service", "linked"),
					installedUnitFile("d.service", "linked-runtime"),
					installedUnitFile("e.service", "alias"),
					installedUnitFile("f.service", "masked"),
					installedUnitFile("g.service", "masked-runtime"),
					installedUnitFile("h.service", "static"),
					installedUnitFile("i.service", "disabled"),
					installedUnitFile("j.service", "indirect"),
					installedUnitFile("k.service", "generated"),
					installedUnitFile("l.service", "transient"),
					installedUnitFile("m.service", "bad"),
					installedUnitFile("n.service", "new-state"),
					installedUnitFile("o.service", "MASKED"),
					installedUnitFile("a.socket", "enabled"),
				},
			},
			config: func(c *Config) { c.CollectUnitFiles = true },
			want: map[string]string{
				"unit file a.service": "enabled",
				"unit file b.service": "enabled-runtime",
				"unit file c.service": "linked",
				"unit file d.service": "linked-runtime",
				"unit file e.service": "alias",
				"unit file f.service": "masked",
				"unit file g.service": "masked-runtime",
				"unit file h.service": "static",
				"unit file i.service": "disabled",
				"unit file j.service": "indirect",
				"unit file k.service": "generated",
				"unit file l.service": "transient",
				"unit file m.service": "bad",
				"unit file n.service": "none",
				"unit file o.service": "masked",
			},
		},
		"old systemd": {
			systemd: fakeSystemd{
				version: 229,
				units: []dbus.UnitStatus{
					loadedUnit("ssh.service", "active"),
					loadedUnit("nginx.service", "reloading"),
					loadedUnit("ssh.socket", "active"),
				},
				unitFiles: []dbus.UnitFile{
					installedUnitFile("ssh.service", "enabled"),
				},
			},
			config: func(c *Config) { c.CollectUnitFiles = true },
			want: map[string]string{
				"ssh.service":   "active",
				"nginx.service": "active",
			},
		},
		"no units": {
			systemd: fakeSystemd{
				version: 257,
			},
			want: map[string]string{},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &test.systemd)
			if test.config != nil {
				test.config(&c.Config)
			}
			require.NoError(t, c.Init(t.Context()))

			assert.Equal(t, test.want, newTestCharts(t, c).collect())
			if len(test.want) > 0 {
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			}
		})
	}
}

func TestCollector_CollectErrors(t *testing.T) {
	tests := map[string]struct {
		version int
		failing string
		wantErr string
	}{
		"no connection":           {version: 257, failing: callConnect, wantErr: "connect to systemd"},
		"no version":              {version: 257, failing: callGetVersion, wantErr: "get systemd version"},
		"unexpected version":      {version: 1, wantErr: "get systemd version: unexpected version format"},
		"units not listed":        {version: 257, failing: callListUnitsByPatterns, wantErr: "list units"},
		"units not listed on old": {version: 229, failing: callListUnits, wantErr: "list units"},
		"transient property failed": {
			version: 257,
			failing: callGetTransient,
			wantErr: "check whether unit 'ssh.service' is transient",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			systemd := &fakeSystemd{
				version: test.version,
				units:   []dbus.UnitStatus{loadedUnit("ssh.service", "active")},
				failing: test.failing,
			}
			c := newTestCollector(t, systemd)
			c.SkipTransient = true
			require.NoError(t, c.Init(t.Context()))

			assert.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, test.wantErr)

			assert.Equal(t, 2, systemd.calls[callConnect], "connections after two failures")
			if test.failing != callConnect {
				assert.Equal(t, 2, systemd.closed, "closed connections")
			}
		})
	}
}

func TestCollector_ChartsFollowUnits(t *testing.T) {
	systemd := &fakeSystemd{
		version: 257,
		units: []dbus.UnitStatus{
			loadedUnit("ssh.service", "active"),
			loadedUnit("nginx.service", "active"),
		},
	}
	c := newTestCollector(t, systemd)
	require.NoError(t, c.Init(t.Context()))
	charts := newTestCharts(t, c)

	assert.Equal(t, map[string]string{"ssh.service": "active", "nginx.service": "active"}, charts.collect())

	systemd.units = []dbus.UnitStatus{loadedUnit("ssh.service", "failed")}
	assert.Equal(t, map[string]string{"ssh.service": "failed"}, charts.collect())

	systemd.units = nil
	assert.Empty(t, charts.collect())
}

func TestCollector_UnitFilesNotListed(t *testing.T) {
	systemd := &fakeSystemd{
		version:   257,
		units:     []dbus.UnitStatus{loadedUnit("ssh.service", "active")},
		unitFiles: []dbus.UnitFile{installedUnitFile("ssh.service", "enabled")},
		failing:   callListUnitFiles,
	}
	c := newTestCollector(t, systemd)
	c.CollectUnitFiles = true
	c.CollectUnitFilesEvery = confopt.Duration(0)
	require.NoError(t, c.Init(t.Context()))
	charts := newTestCharts(t, c)

	assert.ErrorContains(t, c.Check(t.Context()), "list unit files")
	assert.Equal(t, map[string]string{"ssh.service": "active"}, charts.collect())

	systemd.failing = ""
	assert.Equal(t, map[string]string{"ssh.service": "active", "unit file ssh.service": "enabled"}, charts.collect())

	// The unit is still monitored, and the chart of the unit file stays.
	systemd.failing = callListUnitFiles
	systemd.units = []dbus.UnitStatus{loadedUnit("ssh.service", "failed")}
	assert.Equal(t, map[string]string{"ssh.service": "failed", "unit file ssh.service": "gap"}, charts.collect())

	// The chart of the last unit is removed. After that, there is nothing to report.
	systemd.units = nil
	assert.Equal(t, map[string]string{"unit file ssh.service": "gap"}, charts.collect())
	_, err := collecttest.CollectScalarSeries(c)
	assert.ErrorContains(t, err, "list unit files")

	systemd.failing = ""
	systemd.unitFiles = []dbus.UnitFile{installedUnitFile("ssh.service", "masked")}
	assert.Equal(t, map[string]string{"unit file ssh.service": "masked"}, charts.collect())
	assert.Equal(t, 5, systemd.closed, "the connection is closed after each failure")
	assert.Equal(t, 6, systemd.calls[callConnect])
}

func TestCollector_CanceledWhileListingUnitFiles(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	c := newTestCollector(t, &fakeSystemd{
		version:         257,
		units:           []dbus.UnitStatus{loadedUnit("ssh.service", "active")},
		onListUnitFiles: cancel,
	})
	c.CollectUnitFiles = true
	require.NoError(t, c.Init(ctx))

	_, err := collecttest.CollectScalarSeries(collectWith{
		Collector: c,
		ctx:       ctx,
	})

	assert.ErrorIs(t, err, context.Canceled)
}

func TestCollector_UnitFilesAreListedAtInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		systemd := &fakeSystemd{
			version:   257,
			units:     []dbus.UnitStatus{loadedUnit("ssh.service", "active")},
			unitFiles: []dbus.UnitFile{installedUnitFile("ssh.service", "enabled")},
		}
		c := newTestCollector(t, systemd)
		c.CollectUnitFiles = true
		require.NoError(t, c.Init(t.Context()))
		charts := newTestCharts(t, c)

		require.NoError(t, c.Check(t.Context()))
		systemd.unitFiles = []dbus.UnitFile{installedUnitFile("ssh.service", "masked")}

		want := map[string]string{"ssh.service": "active", "unit file ssh.service": "enabled"}
		assert.Equal(t, want, charts.collect())
		time.Sleep(c.CollectUnitFilesEvery.Duration())
		assert.Equal(t, want, charts.collect())
		assert.Equal(t, 1, systemd.calls[callListUnitFiles])

		time.Sleep(time.Second)
		systemd.failing = callListUnitFiles
		want["unit file ssh.service"] = "gap"
		assert.Equal(t, want, charts.collect())

		// The next collection tries again, without waiting for the interval.
		systemd.failing = ""
		want["unit file ssh.service"] = "masked"
		assert.Equal(t, want, charts.collect())
		assert.Equal(t, want, charts.collect())
		assert.Equal(t, 3, systemd.calls[callListUnitFiles])
	})
}

func TestCollector_TransientPropertyIsQueriedOnce(t *testing.T) {
	permanent, transient := loadedUnit("ssh.service", "active"), loadedUnit("job.service", "active")
	systemd := &fakeSystemd{
		version:   257,
		units:     []dbus.UnitStatus{permanent, transient},
		transient: []string{"job.service"},
	}
	c := newTestCollector(t, systemd)
	c.SkipTransient = true
	require.NoError(t, c.Init(t.Context()))
	charts := newTestCharts(t, c)

	require.NoError(t, c.Check(t.Context()))
	for range 3 {
		assert.Equal(t, map[string]string{"ssh.service": "active"}, charts.collect())
	}
	assert.Equal(t, 2, systemd.calls[callGetTransient], "one request for each unit")

	// A unit that comes back can be another unit with the same name.
	systemd.units = []dbus.UnitStatus{permanent}
	assert.Equal(t, map[string]string{"ssh.service": "active"}, charts.collect())
	systemd.units, systemd.transient = []dbus.UnitStatus{permanent, transient}, nil
	assert.Equal(t, map[string]string{"ssh.service": "active", "job.service": "active"}, charts.collect())
	assert.Equal(t, 3, systemd.calls[callGetTransient])
}

func TestCollector_Cleanup(t *testing.T) {
	systemd := &fakeSystemd{
		version: 257,
		units:   []dbus.UnitStatus{loadedUnit("ssh.service", "active")},
	}
	c := newTestCollector(t, systemd)
	assert.NotPanics(t, func() { c.Cleanup(context.Background()) })

	require.NoError(t, c.Init(t.Context()))
	charts := newTestCharts(t, c)
	for range 3 {
		charts.collect()
	}
	assert.Equal(t, 1, systemd.calls[callConnect])
	assert.Equal(t, 1, systemd.calls[callGetVersion])
	assert.Equal(t, 0, systemd.closed)

	c.Cleanup(context.Background())
	c.Cleanup(context.Background())
	assert.Equal(t, 1, systemd.closed)
}

func TestParseSystemdVersion(t *testing.T) {
	tests := map[string]struct {
		version string
		want    int
		wantErr bool
	}{
		"release":          {version: `"257"`, want: 257},
		"with v":           {version: `"v255"`, want: 255},
		"Debian package":   {version: `"257.13-1~deb13u1"`, want: 257},
		"unknown format":   {version: `"unknown"`, wantErr: true},
		"too short number": {version: `"42"`, wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseSystemdVersion(test.version)

			if test.wantErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, test.want, got)
		})
	}
}

func newTestCollector(t *testing.T, systemd *fakeSystemd) *Collector {
	t.Helper()
	c := New()
	c.connect = systemd.connect
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// testCharts follows the charts of a collector from one collection to the next.
type testCharts struct {
	t         *testing.T
	collector *Collector
	engine    *chartengine.Engine
	names     map[string]string // the unit or unit file of each chart
}

func newTestCharts(t *testing.T, c *Collector) *testCharts {
	t.Helper()
	return &testCharts{
		t:         t,
		collector: c,
		engine:    collecttest.NewChartEngine(t, c),
		names:     make(map[string]string),
	}
}

// collect runs one collection and returns the state that each chart shows: the dimension with the value 1, "none" if all
// values are 0, or "gap" if there are no values.
func (tc *testCharts) collect() map[string]string {
	tc.t.Helper()

	states := make(map[string]string)
	for _, action := range collecttest.CollectPlan(tc.t, tc.collector, tc.engine).Actions {
		switch action := action.(type) {
		case chartengine.CreateChartAction:
			tc.names[action.ChartID] = chartSubject(tc.t, action)
		case chartengine.UpdateChartAction:
			states[tc.names[action.ChartID]] = shownState(tc.t, action.Values)
		case chartengine.RemoveChartAction:
			delete(tc.names, action.ChartID)
		}
	}
	assert.Len(tc.t, states, len(tc.names), "every chart must be updated or removed")
	return states
}

// chartSubject returns the unit or unit file of a chart, and checks that the chart has the labels for it.
func chartSubject(t *testing.T, chart chartengine.CreateChartAction) string {
	t.Helper()

	if chart.Meta.Context == "systemd.unit_file_state" {
		name := chart.Labels["unit_file_name"]
		assert.Equal(t, map[string]string{
			"unit_file_name": name,
			"unit_file_type": strings.TrimPrefix(path.Ext(name), "."),
		}, chart.Labels)
		return "unit file " + name
	}

	name := chart.Labels["unit_name"]
	assert.Equal(t, map[string]string{"unit_name": name}, chart.Labels)
	typ := strings.TrimSuffix(strings.TrimPrefix(chart.Meta.Context, "systemd."), "_unit_state")
	return name + "." + typ
}

func shownState(t *testing.T, values []chartengine.UpdateDimensionValue) string {
	t.Helper()
	require.NotEmpty(t, values)

	var shown []string
	gaps := 0
	for _, value := range values {
		switch {
		case value.IsEmpty:
			gaps++
		case value.Int64 == 1:
			shown = append(shown, value.Name)
		default:
			assert.Zero(t, value.Int64, value.Name)
		}
	}
	switch {
	case gaps == len(values):
		return "gap"
	case len(shown) == 0 && gaps == 0:
		return "none"
	}
	assert.Zero(t, gaps, "a chart with some values only")
	return strings.Join(shown, ", ")
}

// collectWith runs the collection with its own context.
type collectWith struct {
	*Collector
	ctx context.Context
}

func (c collectWith) Collect(context.Context) error {
	return c.Collector.Collect(c.ctx)
}
