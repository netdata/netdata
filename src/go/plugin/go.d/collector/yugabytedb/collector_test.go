// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedb

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func readFixture(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFixture(t, "config.json"),
		readFixture(t, "config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.URL = ""
	require.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())

	c = New()
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func newTestCollector(t testing.TB, response string) (*Collector, func(string)) {
	t.Helper()
	var current atomic.Value
	current.Store(response)
	server := httptest.NewServer(
		http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, current.Load()) }),
	)
	t.Cleanup(server.Close)
	return initCollector(t, server.URL), func(body string) { current.Store(body) }
}

func initCollector(t testing.TB, url string) *Collector {
	t.Helper()
	c := New()
	c.URL = url
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	return c
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		body   string
		status int
		close  bool
	}{
		"invalid exposition":   {body: "invalid data"},
		"unknown server":       {body: sampleText("hybrid_clock_skew", "yb.unknown", 42)},
		"untyped YSQL metrics": {body: `handler_latency_yb_ysqlserver_SQLProcessor_SelectStmt_count{metric_id="yb.ysqlserver"} 1` + "\n"},
		"no selected metrics":  {body: sampleText("unrelated_metric", "yb.master", 1)},
		"unavailable":          {status: http.StatusNotFound},
		"connection refused":   {close: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.status != 0 {
					w.WriteHeader(tc.status)
				}
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(s.Close)
			if tc.close {
				s.Close()
			}
			c := initCollector(t, s.URL)
			require.Error(t, c.Check(t.Context()))
			managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			cycle := managed.CycleController()
			cycle.BeginCycle()
			err := c.Collect(t.Context())
			cycle.AbortCycle()
			assert.Error(t, err)
		})
	}
}

func sampleText(name, server string, value int) string {
	return fmt.Sprintf("# TYPE %s gauge\n%s{metric_id=%q} %d\n", name, name, server, value)
}

func TestCollector_QueryFunctions(t *testing.T) {
	c := New()
	c.Functions.RunningQueries.Disabled = true
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	assert.Equal(t, http.StatusBadRequest, c.funcRouter.Handle(t.Context(), "top-queries", nil).Status)
	assert.Equal(t, http.StatusServiceUnavailable, c.funcRouter.Handle(t.Context(), "running-queries", nil).Status)
}

func TestCollector_Collect(t *testing.T) {
	const role = "yb.ysqlserver"
	limit := sampleText(metricSqlMaxConnTotal, role, 100)
	usage := sampleText(metricSqlConnTotal, role, 7)
	for name, tc := range map[string]struct {
		body            string
		available, used float64
	}{
		"reported capacity": {body: limit + usage, available: 93, used: 7},
		"zero limit":        {body: sampleText(metricSqlMaxConnTotal, role, 0) + usage, available: math.NaN(), used: 7},
		"missing usage":     {body: limit, available: 100, used: math.NaN()},
		"ambiguous usage": {
			body:      limit + usage + metricSqlConnTotal + `{metric_id="yb.ysqlserver",table_name="another"} 8` + "\n",
			available: 100,
			used:      math.NaN(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, tc.body)
			newPoller(t, c)()
			p, ok := c.MetricStore().Read().MeasureSet("connections", nil)
			require.True(t, ok)
			want := []float64{tc.available, tc.used, math.NaN(), math.NaN(), math.NaN()}
			require.Len(t, p.Values, len(want))
			for i, w := range want {
				if math.IsNaN(w) {
					assert.True(t, math.IsNaN(p.Values[i]), "field %d must be a gap", i)
				} else {
					assert.Equal(t, w, p.Values[i])
				}
			}
		})
	}
}

func TestCollector_AbortAndRecover(t *testing.T) {
	const role = "yb.ysqlserver"
	c, respond := newTestCollector(t, sampleText(metricSqlConnTotal, role, 3))
	poll := newPoller(t, c)
	poll()
	before := c.MetricStore().Read().CollectMeta()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	respond("not prometheus")
	cycle.BeginCycle()
	err := c.Collect(t.Context())
	cycle.AbortCycle()
	require.Error(t, err)
	respond(sampleText(metricSqlConnTotal, role, 4))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cycle.BeginCycle()
	err = c.Collect(ctx)
	cycle.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, before.LastSuccessSeq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	_, ok = c.MetricStore().Read().MeasureSet("connections", nil)
	assert.False(t, ok)
	old, ok := c.MetricStore().Read(metrix.ReadRaw()).MeasureSet("connections", nil)
	require.True(t, ok)
	assert.Equal(t, 3.0, old.Values[1])
	poll()
	fresh, ok := c.MetricStore().Read().MeasureSet("connections", nil)
	require.True(t, ok)
	assert.Equal(t, 4.0, fresh.Values[1])
}
