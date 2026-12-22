// SPDX-License-Identifier: GPL-3.0-or-later

package meraki

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	metrixselector "github.com/netdata/netdata/go/plugins/pkg/metrix/selector"
	"github.com/netdata/netdata/go/plugins/plugin/framework/charttpl"
	"github.com/netdata/netdata/go/plugins/plugin/framework/hostoutput"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *lockedBuffer) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

// startManagedJob starts c as a real managed JobV2 that publishes into out.
func startManagedJob(t *testing.T, c *Collector, out *lockedBuffer, publisher *hostoutput.Publisher) *jobruntime.JobV2 {
	t.Helper()
	job := jobruntime.NewJobV2(
		jobruntime.JobV2Config{
			PluginName:  "go.d",
			Name:        "fixture",
			ModuleName:  "meraki",
			FullName:    "meraki_fixture",
			Module:      c,
			Out:         out,
			UpdateEvery: 1,
			Publication: publisher,
		},
	)
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	run := jobruntime.NewManagedRun(t.Context(), nil)
	done := make(chan struct{})
	go func() { defer close(done); job.StartManaged(run) }()
	t.Cleanup(func() {
		run.Stop(nil)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("managed job did not stop")
		}
		c.Cleanup(context.Background())
	})
	select {
	case <-run.StartupDone():
	case <-time.After(5 * time.Second):
		t.Fatal("managed startup blocked")
	}
	require.NoError(t, run.StartupErr())
	return job
}

func TestManagedDevicePublicationAndRetirement(t *testing.T) {
	f, server := newFixtureAPI(t)
	f.set("/organizations/org/devices/availabilities", fixtureResponse{
		body: `[]`,
	})
	c := configuredCollector(server)
	out := &lockedBuffer{}
	publisher := hostoutput.New()
	job := startManagedJob(t, c, out, publisher)
	statusBegin := regexp.MustCompile(`(?m)^BEGIN '[^']+_data_collection_status'`)
	tick := func() string {
		t.Helper()
		before := out.String()
		count := len(statusBegin.FindAllStringIndex(before, -1))
		require.Eventually(t, func() bool {
			if len(statusBegin.FindAllStringIndex(out.String(), -1)) > count {
				return true
			}
			job.Tick(0)
			return false
		}, 4*time.Second, 120*time.Millisecond)
		return strings.TrimPrefix(out.String(), before)
	}
	assigned := contextOf(t, metricDeviceAssigned)
	availability := contextOf(t, metricDeviceAvailabilityStatus)
	begun := func(tick string) map[string]bool {
		contexts, _ := wireCharts(out.String())
		return begunContexts(tick, contexts)
	}
	wire := tick()
	device := readDevices(c)["S1"]
	guid := device.Scope.GUID
	require.NotEmpty(t, guid)
	assert.Contains(t, wire, "HOST_DEFINE '"+guid+"' 'Access Point'")
	assert.True(t, begun(wire)[assigned])
	assert.False(t, begun(wire)[availability])
	require.Equal(t, 1, publisher.OwnerCount(guid))

	f.set("/organizations/org/devices/availabilities", fixtureResponse{
		body: `[{"serial":"S1","status":"online"}]`,
	})
	wire = tick()
	assert.True(t, begun(wire)[availability])
	assert.Equal(t, wantStatus("online"), readDevices(c)["S1"].Values)
	f.set("/organizations/org/devices/availabilities", fixtureResponse{
		body: `[]`,
	})
	wire = tick()
	assert.False(t, begun(wire)[availability])
	require.Equal(t, 1, publisher.OwnerCount(guid))

	f.set("/organizations/org/devices", fixtureResponse{
		body: `[]`,
	})
	for range 3 {
		tick()
	}
	require.Equal(t, 1, publisher.OwnerCount(guid))
	f.set("/organizations/org/devices", fixtureResponse{
		status: 500,
		body:   `{}`,
	})
	for range 3 {
		wire = tick()
		assert.False(t, begun(wire)[assigned])
		require.Equal(t, 1, publisher.OwnerCount(guid), "failures must not advance scope retirement")
	}
	f.set("/organizations/org/devices", fixtureResponse{
		body: `[]`,
	})
	for range 3 {
		tick()
	}
	assert.Equal(t, 0, publisher.OwnerCount(guid))
	assert.Contains(t, out.String(), "obsolete")
}

func TestManagedTrafficPlacementAndFloatValues(t *testing.T) {
	_, c, _ := newTrafficFixture(t)
	out := &lockedBuffer{}
	job := startManagedJob(t, c, out, hostoutput.New())
	uplinkTraffic := contextOf(t, metricApplianceUplinkTrafficSent)
	require.Eventually(t, func() bool {
		if _, hosts := wireCharts(out.String()); hosts[uplinkTraffic] != nil {
			return true
		}
		job.Tick(0)
		return false
	}, 5*time.Second, 120*time.Millisecond)

	// Switch port charts belong to the switch's node; uplink traffic to the job's node.
	wire := out.String()
	guid := readDevices(c)["S1"].Scope.GUID
	require.NotEmpty(t, guid)
	assert.Equal(t, map[string]map[string]bool{
		contextOf(t, metricSwitchPortTrafficSent):        {guid: true},
		contextOf(t, metricSwitchPortTrafficIntervalAge): {guid: true},
		contextOf(t, metricSwitchPortPacketsSent):        {guid: true},
		uplinkTraffic: {"": true},
	}, placementOf(t, wire,
		metricSwitchPortTrafficSent,
		metricSwitchPortTrafficIntervalAge,
		metricSwitchPortPacketsSent,
		metricApplianceUplinkTrafficSent,
	))
	for _, value := range []string{"10.5", "20.25", "2.5", "3.25"} {
		assert.Regexp(t, regexp.MustCompile(`(?m)^SET '[^']+' = `+regexp.QuoteMeta(value)+`$`), wire)
	}
}

var (
	wireHostLine  = regexp.MustCompile(`^HOST '([^']*)'$`)
	wireChartLine = regexp.MustCompile(`^CHART '([^']*)' '[^']*' '[^']*' '[^']*' '[^']*' '([^']*)' `)
	wireBeginLine = regexp.MustCompile(`^BEGIN '([^']*)'`)
)

// wireCharts reads the chart definitions in wire: the context of each chart ID and, per context, the hosts its charts
// are defined under.
func wireCharts(wire string) (contexts map[string]string, hosts map[string]map[string]bool) {
	contexts = make(map[string]string)
	hosts = make(map[string]map[string]bool)
	host := ""
	for _, line := range strings.Split(wire, "\n") {
		if m := wireHostLine.FindStringSubmatch(line); m != nil {
			host = m[1]
		}
		if m := wireChartLine.FindStringSubmatch(line); m != nil {
			contexts[m[1]] = m[2]
			if hosts[m[2]] == nil {
				hosts[m[2]] = make(map[string]bool)
			}
			hosts[m[2]][host] = true
		}
	}
	return contexts, hosts
}

// begunContexts returns the contexts of the charts that tick sends values for.
func begunContexts(tick string, contexts map[string]string) map[string]bool {
	begun := make(map[string]bool)
	for _, line := range strings.Split(tick, "\n") {
		if m := wireBeginLine.FindStringSubmatch(line); m != nil {
			begun[contexts[m[1]]] = true
		}
	}
	return begun
}

// placementOf returns, for the chart of each metric that wire defines, the hosts it is defined under.
func placementOf(t *testing.T, wire string, metrics ...string) map[string]map[string]bool {
	t.Helper()
	_, hosts := wireCharts(wire)
	placement := make(map[string]map[string]bool)
	for _, metric := range metrics {
		chartContext := contextOf(t, metric)
		if defined, ok := hosts[chartContext]; ok {
			placement[chartContext] = defined
		}
	}
	return placement
}

// contextOf returns the context of the chart whose dimension selects metric in the live template.
func contextOf(t *testing.T, metric string) string {
	t.Helper()
	charts, err := collecttest.ChartTemplateCharts(chartTemplateYAML)
	require.NoError(t, err)
	var found []string
	for chartContext, chart := range charts {
		if slices.ContainsFunc(chart.Dimensions, func(dim charttpl.Dimension) bool {
			return selectsMetric(t, dim.Selector, metric)
		}) {
			found = append(found, chartContext)
		}
	}
	require.Len(t, found, 1, "charts selecting %s", metric)
	return found[0]
}

func selectsMetric(t *testing.T, selector, metric string) bool {
	t.Helper()
	compiled, err := metrixselector.ParseCompiled(selector)
	require.NoErrorf(t, err, "selector %q", selector)
	return slices.Contains(compiled.Meta().MetricNames, metric)
}
