// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ServiceStatus(t *testing.T) {
	for name, test := range map[string]struct {
		monitor    int // the bits of Monitor_State in Monit
		errorFlags int
		want       string
	}{
		"monitored without errors":                  {monitor: 1, want: "ok"},
		"monitored with an error":                   {monitor: 1, errorFlags: 512, want: "error"},
		"monitored with several errors":             {monitor: 1, errorFlags: 384, want: "error"},
		"not monitored":                             {monitor: 0, want: "not_monitored"},
		"not monitored with an error":               {monitor: 0, errorFlags: 1, want: "not_monitored"},
		"initializing":                              {monitor: 2, want: "initializing"},
		"initializing with an error":                {monitor: 2, errorFlags: 1, want: "initializing"},
		"waiting before the first check":            {monitor: 2 | 4, want: "initializing"},
		"waiting before the first check with error": {monitor: 2 | 4, errorFlags: 1, want: "initializing"},
		"waiting after a check":                     {monitor: 1 | 4, want: "ok"},
		"waiting after a failed check":              {monitor: 1 | 4, errorFlags: 512, want: "error"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, statusXML("server", fmt.Sprintf(
				`<service type="2"><name>file</name><status>%d</status><monitor>%d</monitor></service>`,
				test.errorFlags, test.monitor,
			)))
			assert.Equal(t, map[string]string{"file/file": test.want}, newServiceCharts(t, c).collect(t, "server"))
		})
	}
}

func TestCollector_ServiceTypes(t *testing.T) {
	// The fixture covers the other types.
	c := newTestCollector(t, statusXML("server", `<service type="6"><name>pipe</name><monitor>1</monitor></service>
        <service type="7"><name>script</name><monitor>1</monitor></service>
        <service type="99"><name>new</name><monitor>1</monitor></service>`))
	assert.Equal(t, map[string]string{
		"fifo/pipe":      "ok",
		"program/script": "ok",
		"unknown/new":    "ok",
	}, newServiceCharts(t, c).collect(t, "server"))
}

func TestCollector_ChartLifecycle(t *testing.T) {
	const (
		web    = `<service type="3"><name>web</name><monitor>1</monitor></service>`
		worker = `<service type="3"><name>web_worker</name><monitor>1</monitor><status>1</status></service>`
		file   = `<service type="2"><name>web</name><monitor>1</monitor></service>`
	)
	full := statusXML("server", web+worker+file)
	const recovered = `<service type="3"><name>web_worker</name><monitor>1</monitor></service>`
	responses := []string{
		full,
		full,
		"<monit>",
		statusXML("server", web+recovered+file),
		statusXML("renamed", worker+file),
	}
	for range 12 { // Outlast metric-store retention before the checks return.
		responses = append(responses, statusXML("renamed", ""))
	}
	c := newTestCollector(t, append(responses, full)...)
	require.NoError(t, c.Check(t.Context()))
	charts := newServiceCharts(t, c)
	want := map[string]string{"process/web": "ok", "process/web_worker": "error", "file/web": "ok"}
	assert.Equal(t, want, charts.collect(t, "server"))

	collectFailure(t, c, t.Context())
	uptime, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("uptime", nil)
	require.True(t, ok)
	assert.Equal(t, float64(42), uptime)
	assert.Equal(t, map[string]string{
		"process/web":        "ok",
		"process/web_worker": "ok",
		"file/web":           "ok",
	}, charts.collect(t, "server"))

	// Removing web used to remove web_worker as well. A hostname change must only refresh labels.
	assert.Equal(t, map[string]string{"process/web_worker": "error", "file/web": "ok"}, charts.collect(t, "renamed"))
	for range 12 {
		assert.Empty(t, charts.collect(t, "renamed"))
	}
	assert.Equal(t, want, charts.collect(t, "server"))
}

func TestCollector_ServicesWithOneChartID(t *testing.T) {
	const (
		dotted      = `<service type="2"><name>app.one</name><monitor>1</monitor></service>`
		underscored = `<service type="2"><name>app_one</name><monitor>1</monitor><status>1</status></service>`
		backslashed = `<service type="2"><name>app\one</name><monitor>2</monitor></service>`
		spaced      = `<service type="2"><name>app one</name><monitor>1</monitor></service>`
		quoted      = `<service type="2"><name>app'_one</name><monitor>1</monitor></service>`
		slashed     = `<service type="2"><name>app/one</name><monitor>0</monitor></service>`
	)
	// A slash stays in the chart ID, so app/one has its own chart.
	for name, test := range map[string]struct {
		responses []string
		want      []map[string]string
	}{
		"the first check has the chart": {
			responses: []string{backslashed + slashed + underscored + spaced + quoted},
			want: []map[string]string{
				{`file/app\one`: "initializing", "file/app/one": "not_monitored"},
			},
		},
		"the check keeps the chart when the order changes": {
			responses: []string{dotted + underscored, underscored + dotted, dotted + underscored},
			want: []map[string]string{
				{"file/app.one": "ok"},
				{"file/app.one": "ok"},
				{"file/app.one": "ok"},
			},
		},
		"another check gets the chart when the check is gone": {
			responses: []string{dotted + underscored, underscored, dotted + underscored},
			want: []map[string]string{
				{"file/app.one": "ok"},
				{"file/app_one": "error"},
				{"file/app_one": "error"},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var responses []string
			for _, services := range test.responses {
				responses = append(responses, statusXML("server", services))
			}
			c := newTestCollector(t, responses...)
			charts := newServiceCharts(t, c)
			for _, want := range test.want {
				assert.Equal(t, want, charts.collect(t, "server"))
			}
		})
	}
}

func TestCollector_WarnsAboutEverySkippedService(t *testing.T) {
	data := statusXML("server", `<service type="2"><name>app.one</name><monitor>1</monitor></service>
        <service type="2"><name>app_one</name><monitor>1</monitor></service>
        <service type="2"><name>app.two</name><monitor>1</monitor></service>
        <service type="2"><name>app_two</name><monitor>1</monitor></service>`)
	c := newTestCollector(t, data, data)
	var log strings.Builder
	c.Logger = logger.NewWithWriter(&log)

	charts := newServiceCharts(t, c)
	charts.collect(t, "server")
	charts.collect(t, "server")

	assert.Equal(t, 2, strings.Count(log.String(), "skipping service check"))
	assert.Contains(t, log.String(), "app_one")
	assert.Contains(t, log.String(), "app_two")
}

func statusXML(host, services string) string {
	return "<monit><server><uptime>42</uptime><localhostname>" + host + "</localhostname></server>" + services + "</monit>"
}

// serviceCharts follows the labels actually published for each chart across collections.
type serviceCharts struct {
	collector *Collector
	engine    *chartengine.Engine
	labels    map[string]map[string]string
}

func newServiceCharts(t *testing.T, c *Collector) *serviceCharts {
	t.Helper()
	return &serviceCharts{
		collector: c,
		engine:    collecttest.NewChartEngine(t, c),
		labels:    make(map[string]map[string]string),
	}
}

func (charts *serviceCharts) collect(t *testing.T, hostname string) map[string]string {
	t.Helper()
	states := make(map[string]string)
	for _, action := range collecttest.CollectPlan(t, charts.collector, charts.engine).Actions {
		switch a := action.(type) {
		case chartengine.CreateChartAction:
			if len(a.Labels) != 0 {
				charts.labels[a.ChartID] = a.Labels
			}
		case chartengine.UpdateChartLabelsAction:
			charts.labels[a.ChartID] = a.Labels
		case chartengine.RemoveChartAction:
			delete(charts.labels, a.ChartID)
		case chartengine.UpdateChartAction:
			labels, ok := charts.labels[a.ChartID]
			if !ok {
				continue
			}
			assert.Equal(t, hostname, labels["server_hostname"])
			name := labels["service_check_type"] + "/" + labels["service_check_name"]
			var active []string
			for _, value := range a.Values {
				assert.False(t, value.IsEmpty, name)
				if value.Int64 == 1 {
					active = append(active, value.Name)
				} else {
					assert.Zero(t, value.Int64, name)
				}
			}
			require.Len(t, active, 1, name)
			states[name] = active[0]
		}
	}
	assert.Len(t, states, len(charts.labels), "each service must be updated or removed")
	return states
}
