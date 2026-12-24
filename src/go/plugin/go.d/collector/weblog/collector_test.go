// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	v, err := os.ReadFile(path)
	require.NoError(t, err)
	return v
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	collr := New()

	assert.NoError(t, collr.Init(context.Background()))
}

func TestCollector_Init_ErrorOnCreatingURLPatterns(t *testing.T) {
	collr := New()
	collr.URLPatterns = []userPattern{{Match: "* !*"}}

	assert.Error(t, collr.Init(context.Background()))
}

func TestCollector_Init_ErrorOnCreatingCustomFields(t *testing.T) {
	collr := New()
	collr.CustomFields = []customField{{Patterns: []userPattern{{Name: "p1", Match: "* !*"}}}}

	assert.Error(t, collr.Init(context.Background()))
}

func TestCollector_Check(t *testing.T) {
	collr := New()
	defer collr.Cleanup(context.Background())
	collr.Path = "testdata/common.log"
	require.NoError(t, collr.Init(context.Background()))

	assert.NoError(t, collr.Check(context.Background()))
}

func TestCollector_Check_ErrorOnCreatingLogReaderNoLogFile(t *testing.T) {
	collr := New()
	defer collr.Cleanup(context.Background())
	collr.Path = "testdata/not_exists.log"
	require.NoError(t, collr.Init(context.Background()))

	assert.Error(t, collr.Check(context.Background()))
}

func TestCollector_Check_ErrorOnCreatingParserUnknownFormat(t *testing.T) {
	collr := New()
	defer collr.Cleanup(context.Background())
	collr.Path = "testdata/custom.log"
	require.NoError(t, collr.Init(context.Background()))

	assert.Error(t, collr.Check(context.Background()))
}

func TestCollector_Check_ErrorOnCreatingParserEmptyLine(t *testing.T) {
	collr := New()
	defer collr.Cleanup(context.Background())
	collr.Path = "testdata/custom.log"
	collr.ParserConfig.LogType = logs.TypeCSV
	collr.ParserConfig.CSV.Format = "$one $two"
	require.NoError(t, collr.Init(context.Background()))

	assert.Error(t, collr.Check(context.Background()))
}

func TestCollector_Cleanup(t *testing.T) { New().Cleanup(t.Context()) }

func startLog(t testing.TB, c *Collector, sample string) {
	t.Helper()
	c.Path = filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(c.Path, []byte(sample), 0600))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
}

func appendLog(t testing.TB, c *Collector, lines string) {
	t.Helper()
	f, err := os.OpenFile(c.Path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = f.WriteString(lines)
	require.NoError(t, f.Close())
	require.NoError(t, err)
}

func setupFullLog(c *Collector) {
	c.CSV.Format = `$host:$server_port $remote_addr - - $time_local "$request" $status $body_bytes_sent $request_length $request_time $upstream_response_time $scheme $ssl_protocol $ssl_cipher $side $drink $random_time_field`
	c.URLPatterns = []userPattern{
		{Name: "com", Match: "~ com$"},
		{Name: "org", Match: "~ org$"},
		{Name: "net", Match: "~ net$"},
		{Name: "not_match", Match: "* !*"},
	}
	c.CustomFields = customPatterns()
	c.CustomTimeFields = []customTimeField{{Name: "random_time_field", Histogram: []float64{0.0001, 0.0003}}}
	c.Histogram = []float64{.0001, .00025, .0005}
}

func customPatterns() []customField {
	return []customField{
		{Name: "side", Patterns: []userPattern{{Name: "dark", Match: "= dark"}, {Name: "light", Match: "= light"}}},
		{Name: "drink", Patterns: []userPattern{{Name: "beer", Match: "= beer"}, {Name: "wine", Match: "= wine"}}},
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		file  string
		setup func(*Collector)
		want  map[string]float64
	}{
		"full": {
			file:  "full.log",
			setup: setupFullLog,
			want: map[string]float64{
				"requests":                     500,
				"req_unmatched":                48,
				"bytes_received":               1374096,
				"bytes_sent":                   1373185,
				"req_ipv4":                     275,
				"req_ipv6":                     177,
				"uniq_ipv4":                    3,
				"uniq_ipv6":                    2,
				"req_proc_time_min":            2,
				"req_proc_time_max":            497,
				"req_proc_time_avg":            244,
				"upstream_resp_time_min":       7,
				"upstream_resp_time_max":       497,
				"upstream_resp_time_avg":       255,
				`req_type{type="success"}`:     284,
				`req_type{type="bad"}`:         49,
				`req_type{type="redirect"}`:    119,
				`req_type{type="error"}`:       0,
				"resp_1xx":                     110,
				"resp_2xx":                     128,
				"resp_3xx":                     119,
				"resp_4xx":                     95,
				"resp_5xx":                     0,
				`resp_code_1xx{code="101"}`:    50,
				`resp_code_4xx{code="401"}`:    46,
				`req_scheme{scheme="https"}`:   234,
				`req_method{method="GET"}`:     156,
				`req_port{port="80"}`:          96,
				`req_vhost{vhost="localhost"}`: 102,
				`req_version{version="2.0"}`:   141,
				`req_ssl_cipher_suite{cipher="AES256-SHA"}`: 101,
				`req_ssl_proto{protocol="TLSv1.2"}`:         73,
				`req_url_ptn{pattern="com"}`:                120,
				`req_url_ptn{pattern="not_match"}`:          0,
				`url_0_req_method{method="GET"}`:            38,
				`url_0_resp_code{code="200"}`:               13,
				"url_0_bytes_received":                      379864,
				"url_0_bytes_sent":                          372669,
				"url_0_req_proc_time_avg":                   209,
				"url_3_req_proc_time_avg":                   0,
				`field_0{pattern="dark"}`:                   231,
				`field_1{pattern="beer"}`:                   221,
				"time_0_avg":                                230,
				"req_proc_time_hist_count":                  402,
				"upstream_resp_time_hist_count":             452,
				"time_0_hist_count":                         452,
			},
		},
		"common": {
			file: "common.log",
			setup: func(c *Collector) {
				c.CSV.Format = `$remote_addr - - $time_local "$request" $status $body_bytes_sent`
				c.GroupRespCodes = false
			},
			want: map[string]float64{
				"requests":              500,
				"req_unmatched":         44,
				"bytes_received":        0,
				"bytes_sent":            1388056,
				`resp_code{code="200"}`: 43,
				"uniq_ipv4":             3,
				"uniq_ipv6":             2,
			},
		},
		"IIS": {
			file: "u_ex221107.log",
			setup: func(c *Collector) {
				c.CSV.Format = "- - $host $request_method $request_uri - $server_port - - - - $status - - $request_time"
				c.GroupRespCodes = false
			},
			want: map[string]float64{
				"requests":                 168,
				"req_unmatched":            16,
				"req_proc_time_avg":        5,
				`resp_code{code="304"}`:    11,
				`req_type{type="success"}`: 110,
			},
		},
		"custom": {
			file: "custom.log",
			setup: func(c *Collector) {
				c.CSV.Format = "$side $drink"
				c.CSV.FieldsPerRecord = 2
				c.CustomFields = customPatterns()
			},
			want: map[string]float64{
				"requests":                 100,
				"req_unmatched":            8,
				`field_0{pattern="dark"}`:  46,
				`field_0{pattern="light"}`: 46,
				`field_1{pattern="beer"}`:  52,
				`field_1{pattern="wine"}`:  40,
			},
		},
		"times": {
			file: "custom_time_fields.log",
			setup: func(c *Collector) {
				c.CSV.Format = "$time1 $time2"
				c.CustomTimeFields = []customTimeField{{Name: "time1", Histogram: []float64{.001}}, {Name: "time2", Histogram: []float64{.0001, .0002}}}
			},
			want: map[string]float64{
				"requests":                        72,
				"time_0_min":                      121,
				"time_0_max":                      431,
				"time_0_avg":                      224,
				"time_1_min":                      123,
				"time_1_max":                      321,
				"time_1_avg":                      255,
				`time_0_hist_bucket{le="0.001"}`:  72,
				`time_1_hist_bucket{le="0.0001"}`: 0,
			},
		},
		"numeric": {
			file: "custom_time_fields.log",
			setup: func(c *Collector) {
				c.CSV.Format = "$numeric1 $numeric2"
				c.CustomNumericFields = []customNumericField{{Name: "numeric1", Units: "bytes"}, {Name: "numeric2", Units: "requests"}}
			},
			want: map[string]float64{
				"requests":      72,
				"numeric_0_min": 121,
				"numeric_0_max": 431,
				"numeric_0_avg": 224,
				"numeric_1_min": 123,
				"numeric_1_max": 321,
				"numeric_1_avg": 255,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.LogType = logs.TypeCSV
			tc.setup(c)
			lines := string(readFile(t, "testdata/"+tc.file))
			startLog(t, c, lines)
			collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
			appendLog(t, c, lines)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			assertMetrics(t, c, tc.want)
		})
	}
}

func assertMetrics(t *testing.T, c *Collector, want map[string]float64) {
	t.Helper()
	got := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		labels.Range(func(key, v string) bool {
			if key != "measure_field" {
				name += fmt.Sprintf("{%s=%q}", key, v)
			}
			return true
		})
		got[name] = value
	})
	assert.Subset(t, got, want)
}

func TestCollector_Intervals(t *testing.T) {
	c := New()
	c.LogType = logs.TypeJSON
	c.Histogram = []float64{.1, .2}
	c.URLPatterns = []userPattern{{Name: "api.v1", Match: "* /api/*"}, {Name: "api_v1", Match: "* *"}}
	c.CustomTimeFields = []customTimeField{{Name: "timer", Histogram: []float64{.05, .1}}}
	c.CustomNumericFields = []customNumericField{{Name: "cost", Units: "credits", Multiplier: 100, Divisor: 10}}
	const sample = `{"remote_addr":"192.0.2.1","request":"GET /api/v1 HTTP/1.1","status":200,"request_time":"0.100","upstream_response_time":"0.05, 0.05","timer":"0.100","cost":"2.50"}` + "\n"
	startLog(t, c, sample)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	assertMetrics(
		t,
		c,
		map[string]float64{
			"requests":                             0,
			"req_proc_time_avg":                    0,
			"uniq_ipv4":                            0,
			`req_proc_time_hist_bucket{le="+Inf"}`: 0,
		},
	)
	appendLog(t, c, sample+
		`{"remote_addr":"192.0.2.1","request":"POST / HTTP/1.1","status":429,"request_time":"0.200","ssl_protocol":"TLSv1.3","ssl_cipher":"TLS_AES_256_GCM_SHA384"}`+"\n"+
		`{"remote_addr":"2001:db8::1","status":500,"request_time":"0.201","upstream_response_time":"0.400"}`+"\n"+
		`{"status":101,"request_time":"12.000"}`+"\n")
	plan := collecttest.CollectPlan(t, c, engine)
	assertMetrics(t, c, map[string]float64{
		"requests":                                  4,
		"uniq_ipv4":                                 1,
		"uniq_ipv6":                                 1,
		"req_ipv4":                                  2,
		"req_ipv6":                                  1,
		`req_type{type="success"}`:                  3,
		`req_type{type="error"}`:                    1,
		"req_proc_time_avg":                         167000,
		"req_proc_time_max":                         201000,
		`req_proc_time_hist_bucket{le="0.1"}`:       1,
		`req_proc_time_hist_bucket{le="0.2"}`:       1,
		`req_proc_time_hist_bucket{le="+Inf"}`:      1,
		`upstream_resp_time_hist_bucket{le="0.1"}`:  1,
		`upstream_resp_time_hist_bucket{le="+Inf"}`: 1,
		`time_0_hist_bucket{le="0.1"}`:              1,
		"numeric_0_avg":                             250,
		`req_ssl_proto{protocol="TLSv1.3"}`:         1,
		`req_ssl_cipher_suite{cipher="TLS_AES_256_GCM_SHA384"}`: 1,
		`req_url_ptn{pattern="api.v1"}`:                         1,
		`req_url_ptn{pattern="api_v1"}`:                         1,
		"url_0_req_proc_time_avg":                               100000,
		"url_1_req_proc_time_avg":                               200000,
	})
	// Both pattern names must survive chart ID normalization.
	averages := make(map[string]int64)
	for _, a := range plan.Actions {
		if update, ok := a.(chartengine.UpdateChartAction); ok {
			for _, v := range update.Values {
				if v.Name == "avg" && strings.HasPrefix(update.ChartID, "url_pattern_") {
					averages[update.ChartID] = v.Int64
				}
			}
		}
	}
	assert.Equal(t, map[string]int64{
		"url_pattern_api.v1_request_processing_time": 100000,
		"url_pattern_api_v1_request_processing_time": 200000,
	}, averages)
	for range 12 {
		collecttest.CollectPlan(t, c, engine)
	}
	assertMetrics(t, c, map[string]float64{
		"requests":                            4,
		"uniq_ipv4":                           0,
		"uniq_ipv6":                           0,
		"req_proc_time_avg":                   0,
		"upstream_resp_time_max":              0,
		"time_0_max":                          0,
		"numeric_0_min":                       0,
		"url_0_req_proc_time_avg":             0,
		`req_ssl_proto{protocol="TLSv1.3"}`:   1,
		`req_proc_time_hist_bucket{le="0.1"}`: 1,
	})
	appendLog(t, c, sample)
	collecttest.CollectPlan(t, c, engine)
	assertMetrics(
		t,
		c,
		map[string]float64{
			"requests":                            5,
			"req_proc_time_avg":                   100000,
			"uniq_ipv4":                           1,
			`req_proc_time_hist_bucket{le="0.1"}`: 2,
		},
	)
}

func TestCollector_ReadErrors(t *testing.T) {
	c := New()
	c.LogType = logs.TypeJSON
	const record = `{"status":200}` + "\n"
	startLog(t, c, record)
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	appendLog(t, c, record+"{bad\n")
	cycle.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cycle.CommitCycleSuccess())
	assertMetrics(t, c, map[string]float64{"requests": 1})
	appendLog(t, c, "{bad\n"+record)
	cycle.BeginCycle()
	require.ErrorContains(t, c.Collect(t.Context()), "json parse")
	cycle.AbortCycle()
	_, fresh := c.MetricStore().Read().Value("requests", nil)
	assert.False(t, fresh)
	last, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("requests", nil)
	require.True(t, ok)
	assert.Equal(t, 1.0, last)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assertMetrics(t, c, map[string]float64{"requests": 2})
}

func TestCollector_ChartConfig(t *testing.T) {
	for name, setup := range map[string]func(*Collector){
		"duplicate pattern": func(c *Collector) {
			c.URLPatterns = []userPattern{{Name: "api", Match: "* *"}, {Name: "api", Match: "* *"}}
		},
		"invalid field":   func(c *Collector) { c.CustomTimeFields = []customTimeField{{Name: "a b"}} },
		"nonfinite bound": func(c *Collector) { c.Histogram = []float64{math.Inf(1)} },
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.LogType = logs.TypeJSON
			setup(c)
			c.Path = filepath.Join(t.TempDir(), "access.log")
			require.NoError(t, os.WriteFile(c.Path, []byte(`{"status":200,"a b":1}`+"\n"), 0600))
			defer c.Cleanup(context.Background())
			require.NoError(t, c.Init(t.Context()))
			require.Error(t, c.Check(t.Context()))
		})
	}
}
