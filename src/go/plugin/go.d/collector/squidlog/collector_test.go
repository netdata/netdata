// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, &Collector{},
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		path    string
		format  string
		wantErr bool
	}{
		"native log":      {path: "testdata/access.log"},
		"missing file":    {path: "testdata/not_exists.log", wantErr: true},
		"unknown format":  {path: "testdata/unknown.log", wantErr: true},
		"no known fields": {path: "testdata/access.log", format: "$one $two", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Path = tc.path
			if tc.format != "" {
				c.CSV.Format = tc.format
			}
			t.Cleanup(func() { c.Cleanup(context.Background()) })
			require.NoError(t, c.Init(t.Context()))
			err := c.Check(t.Context())
			if tc.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context())
}

func startLog(t testing.TB, c *Collector, sample string) {
	t.Helper()
	c.Path = filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(c.Path, []byte(sample), 0600))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
}

func appendLog(t testing.TB, c *Collector, records string) {
	t.Helper()
	f, err := os.OpenFile(c.Path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = f.WriteString(records)
	require.NoError(t, f.Close())
	require.NoError(t, err)
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	data := string(readFile(t, "testdata/access.log"))
	startLog(t, c, data)
	appendLog(t, c, data)

	want := map[string]float64{
		"bytes_sent":                                                 6827357,
		`cache_error_tag{tag="ABORTED"}`:                             326,
		`cache_handling_tag{tag="CF"}`:                               154,
		`cache_handling_tag{tag="CLIENT"}`:                           172,
		`cache_load_source_tag{tag="MEM"}`:                           172,
		`cache_object_tag{tag="NEGATIVE"}`:                           308,
		`cache_object_tag{tag="STALE"}`:                              172,
		`cache_result_code{code="NONE"}`:                             158,
		`cache_result_code{code="TCP_CF_NEGATIVE_NEGATIVE_ABORTED"}`: 154,
		`cache_result_code{code="UDP_CLIENT_STALE_MEM_ABORTED"}`:     172,
		`cache_transport_tag{tag="NONE"}`:                            158,
		`cache_transport_tag{tag="TCP"}`:                             154,
		`cache_transport_tag{tag="UDP"}`:                             172,
		`hier_code{code="CACHE_DIGEST_HIT"}`:                         128,
		`hier_code{code="NO_CACHE_DIGEST_DIRECT"}`:                   130,
		`hier_code{code="PARENT_HIT"}`:                               106,
		`hier_code{code="SINGLE_PARENT"}`:                            120,
		`http_resp_0xx{measure_field="0xx"}`:                         51,
		`http_resp_1xx{measure_field="1xx"}`:                         45,
		`http_resp_2xx{measure_field="2xx"}`:                         62,
		`http_resp_3xx{measure_field="3xx"}`:                         120,
		`http_resp_4xx{measure_field="4xx"}`:                         112,
		`http_resp_5xx{measure_field="5xx"}`:                         46,
		`http_resp_6xx{measure_field="6xx"}`:                         48,
		`http_resp_code{code="0"}`:                                   51,
		`http_resp_code{code="100"}`:                                 45,
		`http_resp_code{code="200"}`:                                 62,
		`http_resp_code{code="300"}`:                                 58,
		`http_resp_code{code="304"}`:                                 62,
		`http_resp_code{code="400"}`:                                 56,
		`http_resp_code{code="401"}`:                                 56,
		`http_resp_code{code="500"}`:                                 46,
		`http_resp_code{code="603"}`:                                 48,
		`mime_type{type="application"}`:                              52,
		`mime_type{type="audio"}`:                                    56,
		`mime_type{type="font"}`:                                     44,
		`mime_type{type="image"}`:                                    50,
		`mime_type{type="message"}`:                                  44,
		`mime_type{type="model"}`:                                    62,
		`mime_type{type="multipart"}`:                                61,
		`mime_type{type="text"}`:                                     61,
		`mime_type{type="video"}`:                                    54,
		`req_method{method="COPY"}`:                                  84,
		`req_method{method="GET"}`:                                   70,
		`req_method{method="HEAD"}`:                                  59,
		`req_method{method="OPTIONS"}`:                               99,
		`req_method{method="POST"}`:                                  74,
		`req_method{method="PURGE"}`:                                 98,
		`req_type_bad{measure_field="bad"}`:                          56,
		`req_type_error{measure_field="error"}`:                      94,
		`req_type_redirect{measure_field="redirect"}`:                58,
		`req_type_success{measure_field="success"}`:                  276,
		"requests":                                  500,
		`resp_time_avg{measure_field="avg"}`:        3015931,
		`resp_time_max{measure_field="max"}`:        4988000,
		`resp_time_min{measure_field="min"}`:        1002000,
		`server_address{address="2001:db8:2ce:a"}`:  79,
		`server_address{address="2001:db8:2ce:b"}`:  89,
		`server_address{address="203.0.113.100"}`:   67,
		`server_address{address="203.0.113.200"}`:   70,
		`server_address{address="content-gateway"}`: 87,
		"uniq_clients":                              5,
		"unmatched":                                 16,
	}
	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// A second poll without new records resets gauges but retains every counter.
	want["uniq_clients"] = 0
	want[`resp_time_min{measure_field="min"}`] = 0
	want[`resp_time_max{measure_field="max"}`] = 0
	want[`resp_time_avg{measure_field="avg"}`] = 0
	got, err = collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, want, got)
}

func TestCollector_LateFields(t *testing.T) {
	c := New()
	const sample = "0 10 192.0.2.1 TCP_HIT/200 121 GET - - HIER_NONE/- -\n"
	startLog(t, c, sample)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	assertValue := func(name string, labels metrix.Labels, want float64) {
		t.Helper()
		value, ok := c.MetricStore().Read(metrix.ReadFlatten()).Value(name, labels)
		require.True(t, ok, "%s %v", name, labels)
		assert.Equal(t, want, value, "%s %v", name, labels)
	}
	server := metrix.Labels{"address": "192.0.2.20"}
	mime := metrix.Labels{"type": "application"}
	assertValue("requests", nil, 0)
	_, ok := c.MetricStore().Read().Value("server_address", server)
	assert.False(t, ok)
	_, ok = c.MetricStore().Read().Value("mime_type", mime)
	assert.False(t, ok)

	appendLog(t, c, "1 0 192.0.2.1 TCP_MISS/000 100 GET - - HIER_DIRECT/192.0.2.20 application/json\n"+
		"2 1 2001:db8::1 UDP_HIT/429 200 HEAD - - HIER_NONE/- -\n"+
		"3 1 192.0.2.1 NONE_NONE/603 123 POST - - HIER_NONE/- -\n")
	collecttest.CollectPlan(t, c, engine)
	assertValue("requests", nil, 3)
	assertValue("uniq_clients", nil, 2)
	assertValue("resp_time_avg", metrix.Labels{"measure_field": "avg"}, 666)
	assertValue("req_type_success", metrix.Labels{"measure_field": "success"}, 2)
	assertValue("req_type_error", metrix.Labels{"measure_field": "error"}, 1)
	assertValue("cache_transport_tag", metrix.Labels{"tag": "NONE"}, 2)
	assertValue("server_address", server, 1)
	assertValue("mime_type", mime, 1)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	for range 12 {
		collecttest.CollectPlan(t, c, engine)
	}
	assertValue("uniq_clients", nil, 0)
	assertValue("server_address", server, 1)
	appendLog(t, c, sample)
	collecttest.CollectPlan(t, c, engine)
	assertValue("requests", nil, 4)
	assertValue("uniq_clients", nil, 1)
	assertValue("resp_time_avg", metrix.Labels{"measure_field": "avg"}, 10000)
}

func TestCollector_ReadErrors(t *testing.T) {
	c := New()
	c.LogType = logs.TypeJSON
	const record = `{"resp_time":12}` + "\n"
	startLog(t, c, record)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()

	// A syntax error after a valid record must not lose the consumed record.
	appendLog(t, c, record+"{bad\n")
	cycle.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cycle.CommitCycleSuccess())
	value, ok := c.MetricStore().Read().Value("requests", nil)
	require.True(t, ok)
	assert.Equal(t, 1.0, value)

	appendLog(t, c, "{bad\n"+record)
	cycle.BeginCycle()
	require.ErrorContains(t, c.Collect(t.Context()), "json parse")
	cycle.AbortCycle()
	_, fresh := c.MetricStore().Read().Value("requests", nil)
	assert.False(t, fresh)
	value, ok = c.MetricStore().Read(metrix.ReadRaw()).Value("requests", nil)
	require.True(t, ok)
	assert.Equal(t, 1.0, value)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()

	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"requests":                           2,
		"unmatched":                          0,
		`resp_time_min{measure_field="min"}`: 12000,
		`resp_time_max{measure_field="max"}`: 12000,
		`resp_time_avg{measure_field="avg"}`: 12000,
	}, got)
}
