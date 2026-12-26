// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

func TestExportThroughReceiverAndCharts(t *testing.T) {
	c := New(RuntimeConfig{})
	c.LiveInstrumentation = true
	c.ingress.Admit("fixture-instance", "fixture-service")
	c.targets["fixture-instance"] = targetState{Process: protocol.Process{Application: "fixture-service", PID: 12, UID: 1001}, Status: protocol.Attached}
	token := strings.Repeat("a", 64)
	c.credentials[hashToken(token)] = admission{instance: "fixture-instance", application: "fixture-service"}
	data, err := os.ReadFile("internal/ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	var req collectorv1.ExportMetricsServiceRequest
	require.NoError(t, protojson.Unmarshal(data, &req))
	now := time.Unix(1791540100, 0)
	c.now = func() time.Time { return now }
	send := func() {
		data, err := proto.Marshal(&req)
		require.NoError(t, err)
		r := httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/x-protobuf")
		r.Header.Set("x-netdata-java-token", token)
		w := httptest.NewRecorder()
		c.handleExport(w, r)
		require.Equal(t, 200, w.Code)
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
				require.Equal(t, "fixture-instance", action.Labels["instance"])
				created[action.Meta.Context] = true
			}
		}
		return created
	}
	send()
	require.Equal(t, "Collecting", applications(c)[0].Status)
	require.Len(t, collect(), 3, "pool gauges available before first HTTP interval")
	now = now.Add(time.Second)
	for _, s := range req.ResourceMetrics[0].ScopeMetrics {
		for _, m := range s.Metrics {
			for _, p := range m.GetGauge().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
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
