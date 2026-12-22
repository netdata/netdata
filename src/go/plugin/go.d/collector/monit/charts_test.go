// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	c := New()
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), map[string][]string{
		"service_check_status": serviceStates,
	})
}

func TestCollector_ServiceStates(t *testing.T) {
	// Disabled and initializing take precedence over errors. Waiting and unknown monitor modes use the bitmap.
	c := newTestCollector(t, statusXML("server", `<service type="6"><name>pipe</name><monitor>0</monitor><status>1</status></service>
        <service type="7"><name>script</name><monitor>2</monitor><status>512</status></service>
        <service type="3"><name>worker</name><monitor>4</monitor><status>0</status></service>
        <service type="99"><name>new</name><monitor>99</monitor><status>2048</status></service>`))
	assert.Equal(t, map[string]string{
		"fifo/pipe":      "not_monitored",
		"program/script": "initializing",
		"process/worker": "ok",
		"unknown/new":    "error",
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
	responses := []string{full, full, "<monit>", statusXML("server", web+recovered+file), statusXML("renamed", worker+file)}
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

func TestCollector_ServiceNameSeparators(t *testing.T) {
	const (
		backslash  = `<service type="2"><name>app\one</name><monitor>1</monitor></service>`
		slash      = `<service type="2"><name>app/one</name><monitor>2</monitor></service>`
		underscore = `<service type="2"><name>app_one</name><monitor>1</monitor><status>512</status></service>`
	)
	c := newTestCollector(t, statusXML("server", backslash+slash+underscore), statusXML("server", slash+underscore))
	charts := newServiceCharts(t, c)

	// Only the backslash and underscore share a chart ID. The planner still sees the original labels.
	assert.Equal(t, map[string]string{
		`file/app\one`: "ok",
		"file/app/one": "initializing",
	}, charts.collect(t, "server"))
	assert.Equal(t, map[string]string{
		"file/app_one": "error",
		"file/app/one": "initializing",
	}, charts.collect(t, "server"))
}

func TestCollector_CollidingServiceNames(t *testing.T) {
	const dotted = `<service type="4"><name>app.one</name><monitor>1</monitor></service>`
	const underscored = `<service type="4"><name>app_one</name><monitor>1</monitor><status>1</status></service>`
	c := newTestCollector(t,
		statusXML("server", dotted),
		statusXML("server", underscored+dotted),
		statusXML("server", dotted+underscored),
		statusXML("server", underscored),
	)
	require.NoError(t, c.Check(t.Context()))
	charts := newServiceCharts(t, c)
	assert.Equal(t, map[string]string{"host/app.one": "ok"}, charts.collect(t, "server"))
	assert.Equal(t, map[string]string{"host/app.one": "ok"}, charts.collect(t, "server"))
	assert.Equal(t, map[string]string{"host/app_one": "error"}, charts.collect(t, "server"))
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
