// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestExportThroughReceiverAndCharts(t *testing.T) {
	c := New(RuntimeConfig{})
	c.LiveInstrumentation = true
	c.ingress.Admit(fixtureInstance, fixtureApplication)
	c.targets[fixtureInstance] = targetState{
		Process: protocol.Process{
			Application: fixtureApplication,
			PID:         12,
			UID:         1001,
		},
		Status: protocol.Attached,
	}
	token := strings.Repeat("a", 64)
	c.credentials[hashToken(token)] = admission{
		instance:    fixtureInstance,
		application: fixtureApplication,
	}
	export := readExport(t, fixtureInstance, fixtureApplication)
	now := time.Unix(1791540100, 0)
	c.now = func() time.Time { return now }
	send := func() {
		t.Helper()
		w := sendExport(t, c, token, encodeExport(t, export))
		require.Equal(t, http.StatusOK, w.Code)
		var response collectorv1.ExportMetricsServiceResponse
		require.NoError(t, proto.Unmarshal(w.Body.Bytes(), &response))
		require.Nil(t, response.PartialSuccess)
	}
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(chartTemplateYAML), 1))
	collect := func() map[string]bool {
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		require.NoError(t, cycle.CommitCycleSuccess())
		plan, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		defer func() { require.NoError(t, plan.Commit()) }()
		created := make(map[string]bool)
		for _, a := range plan.Plan().Actions {
			if action, ok := a.(chartengine.CreateChartAction); ok {
				require.Equal(t, fixtureInstance, action.Labels["instance"])
				created[action.Meta.Context] = true
			}
		}
		return created
	}
	send()
	require.Equal(t, "Collecting", applications(c)[0].Status)
	require.Len(t, collect(), 3, "pool gauges available before first HTTP interval")
	now = now.Add(time.Second)
	stampExport(export, now)
	for _, s := range export.ResourceMetrics[0].ScopeMetrics {
		for _, m := range s.Metrics {
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.Count++
				p.BucketCounts[0]++
				*p.Sum += 0.003
			}
		}
	}
	send()
	require.Len(t, collect(), 4)
	now = now.Add(6 * time.Second)
	require.Equal(t, "No fresh data", applications(c)[0].Status)
}
