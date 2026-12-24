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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		setup   func(*Collector)
		wantErr string
	}{
		"default configuration": {
			setup: func(*Collector) {},
		},
		"URL pattern without a name": {
			setup:   func(c *Collector) { c.URLPatterns = []userPattern{{Match: "* !*"}} },
			wantErr: "url_patterns: ",
		},
		"URL pattern with a bad expression": {
			setup:   func(c *Collector) { c.URLPatterns = []userPattern{{Name: "api", Match: "~ ("}} },
			wantErr: "url_patterns: ",
		},
		"custom field without a name": {
			setup: func(c *Collector) {
				c.CustomFields = []customField{{Patterns: []userPattern{{Name: "p1", Match: "* *"}}}}
			},
			wantErr: "custom_fields: ",
		},
		"custom field with a pattern without a match": {
			setup: func(c *Collector) {
				c.CustomFields = []customField{{Name: "side", Patterns: []userPattern{{Name: "dark"}}}}
			},
			wantErr: "custom_fields: ",
		},
		"custom time field without a name": {
			setup:   func(c *Collector) { c.CustomTimeFields = []customTimeField{{}} },
			wantErr: "custom_time_fields: ",
		},
		"custom numeric field without units is left to Check": {
			setup: func(c *Collector) { c.CustomNumericFields = []customNumericField{{Name: "size"}} },
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			test.setup(collr)

			err := collr.Init(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	const jsonLine = `{"status":200,"side":"dark","time":1,"size":1}` + "\n"
	setupJSON := func(setup func(*Collector)) func(*Collector) {
		return func(c *Collector) {
			c.LogType = logs.TypeJSON
			setup(c)
		}
	}

	tests := map[string]struct {
		log     string
		setup   func(*Collector)
		wantErr string
	}{
		"known format": {
			log:   string(readFile(t, "testdata/common.log")),
			setup: func(*Collector) {},
		},
		"no log file": {
			setup:   func(c *Collector) { c.Path = "testdata/not_exists.log" },
			wantErr: "no matched files",
		},
		"empty log": {
			log:     "\n\n",
			setup:   func(*Collector) {},
			wantErr: "the log is empty",
		},
		"unknown format": {
			log:     string(readFile(t, "testdata/custom.log")),
			setup:   func(*Collector) {},
			wantErr: "cannot auto-detect log format",
		},
		"format without known fields": {
			log: string(readFile(t, "testdata/custom.log")),
			setup: func(c *Collector) {
				c.LogType = logs.TypeCSV
				c.CSV.Format = "$one $two"
			},
			wantErr: errEmptyLine.Error(),
		},
		"bad regular expression": {
			log: jsonLine,
			setup: func(c *Collector) {
				c.LogType = logs.TypeRegExp
				c.RegExp.Pattern = "("
			},
			wantErr: "failed to create parser",
		},
		"two URL patterns with one name": {
			log: jsonLine,
			setup: setupJSON(func(c *Collector) {
				c.URLPatterns = []userPattern{{Name: "api", Match: "* /api/*"}, {Name: "api", Match: "* *"}}
			}),
			wantErr: "url_patterns: name 'api' is used more than once",
		},
		"custom time field name with a space": {
			log:     jsonLine,
			setup:   setupJSON(func(c *Collector) { c.CustomTimeFields = []customTimeField{{Name: "time"}, {Name: "a b"}} }),
			wantErr: "custom_time_fields: name 'a b' is empty or has a space",
		},
		"custom numeric field without units": {
			log:   jsonLine,
			setup: setupJSON(func(c *Collector) { c.CustomNumericFields = []customNumericField{{Name: "size"}} }),
		},
		"custom numeric field without units next to another custom field": {
			log: jsonLine,
			setup: setupJSON(func(c *Collector) {
				c.CustomTimeFields = []customTimeField{{Name: "time"}}
				c.CustomNumericFields = []customNumericField{{Name: "size"}}
			}),
			wantErr: "custom_numeric_fields: field 'size': 'units' not set",
		},
		"histogram with an infinite bound": {
			log:     jsonLine,
			setup:   setupJSON(func(c *Collector) { c.Histogram = []float64{0.1, math.Inf(1)} }),
			wantErr: "histogram: +Inf is not a finite number",
		},
		"names of custom fields that the log does not have": {
			log:   `{"status":200}` + "\n",
			setup: setupJSON(func(c *Collector) { c.CustomTimeFields = []customTimeField{{Name: "a b"}} }),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			writeLog(t, collr, test.log)
			test.setup(collr)
			require.NoError(t, collr.Init(t.Context()))

			err := collr.Check(t.Context())

			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestCollector_Check_canBeRepeated(t *testing.T) {
	collr := New()
	writeLog(t, collr, "")
	require.NoError(t, collr.Init(t.Context()))
	require.Error(t, collr.Check(t.Context()))

	appendLog(t, collr, string(readFile(t, "testdata/common.log")))

	require.NoError(t, collr.Check(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	collr := New()

	assert.NotPanics(t, func() { collr.Cleanup(t.Context()) })
	assert.NotPanics(t, func() { collr.Cleanup(t.Context()) })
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
	tests := map[string]struct {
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
				`url_pattern_0_req_method{method="GET"}`:    38,
				`url_pattern_0_resp_code{code="200"}`:       13,
				"url_pattern_0_bytes_received":              379864,
				"url_pattern_0_bytes_sent":                  372669,
				"url_pattern_0_req_proc_time_avg":           209,
				"url_pattern_3_req_proc_time_avg":           0,
				`custom_field_0_requests{pattern="dark"}`:   231,
				`custom_field_1_requests{pattern="beer"}`:   221,
				"custom_time_field_0_time_avg":              230,
				"req_proc_time_hist_count":                  402,
				"upstream_resp_time_hist_count":             452,
				"custom_time_field_0_time_hist_count":       452,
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
				"requests":      100,
				"req_unmatched": 8,
				`custom_field_0_requests{pattern="dark"}`:  46,
				`custom_field_0_requests{pattern="light"}`: 46,
				`custom_field_1_requests{pattern="beer"}`:  52,
				`custom_field_1_requests{pattern="wine"}`:  40,
			},
		},
		"times": {
			file: "custom_time_fields.log",
			setup: func(c *Collector) {
				c.CSV.Format = "$time1 $time2"
				c.CustomTimeFields = []customTimeField{
					{Name: "time1", Histogram: []float64{.001}},
					{Name: "time2", Histogram: []float64{.0001, .0002}},
				}
			},
			want: map[string]float64{
				"requests":                                          72,
				"custom_time_field_0_time_min":                      121,
				"custom_time_field_0_time_max":                      431,
				"custom_time_field_0_time_avg":                      224,
				"custom_time_field_1_time_min":                      123,
				"custom_time_field_1_time_max":                      321,
				"custom_time_field_1_time_avg":                      255,
				`custom_time_field_0_time_hist_bucket{le="0.001"}`:  72,
				`custom_time_field_1_time_hist_bucket{le="0.0001"}`: 0,
			},
		},
		"numeric": {
			file: "custom_time_fields.log",
			setup: func(c *Collector) {
				c.CSV.Format = "$numeric1 $numeric2"
				c.CustomNumericFields = []customNumericField{
					{Name: "numeric1", Units: "bytes"},
					{Name: "numeric2", Units: "requests"},
				}
			},
			want: map[string]float64{
				"requests":                         72,
				"custom_numeric_field_0_value_min": 121,
				"custom_numeric_field_0_value_max": 431,
				"custom_numeric_field_0_value_avg": 224,
				"custom_numeric_field_1_value_min": 123,
				"custom_numeric_field_1_value_max": 321,
				"custom_numeric_field_1_value_avg": 255,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.LogType = logs.TypeCSV
			test.setup(collr)
			lines := string(readFile(t, "testdata/"+test.file))
			startLog(t, collr, lines)
			appendLog(t, collr, lines)

			assert.Subset(t, collectSeries(t, collr), test.want)
			collecttest.AssertChartTemplateSchema(t, collr.ChartTemplateYAML())
			collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_Collect_polls(t *testing.T) {
	const (
		first  = `{"remote_addr":"192.0.2.1","status":200,"request_time":"0.100","time":"300","size":"2.5"}` + "\n"
		second = `{"remote_addr":"192.0.2.1","status":200,"request_time":"0.200","time":"500","size":"3.5"}` + "\n"
	)
	collr := New()
	collr.LogType = logs.TypeJSON
	collr.CustomTimeFields = []customTimeField{{Name: "time"}}
	collr.CustomNumericFields = []customNumericField{{Name: "size", Units: "bytes", Multiplier: 100}}
	startLog(t, collr, first)

	idle := map[string]float64{
		"uniq_ipv4":                        0,
		"req_proc_time_min":                0,
		"req_proc_time_max":                0,
		"req_proc_time_avg":                0,
		"custom_time_field_0_time_avg":     0,
		"custom_numeric_field_0_value_avg": 0,
		"requests":                         0,
		"req_ipv4":                         0,
		`req_type{type="success"}`:         0,
	}
	assert.Subset(t, collectSeries(t, collr), idle, "lines from before the start are not counted")

	appendLog(t, collr, first+second)
	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		"uniq_ipv4":                        1,
		"req_proc_time_min":                100000,
		"req_proc_time_max":                200000,
		"req_proc_time_avg":                150000,
		"custom_time_field_0_time_avg":     400,
		"custom_numeric_field_0_value_avg": 300,
		"requests":                         2,
		"req_ipv4":                         2,
		`req_type{type="success"}`:         2,
	})

	idle["requests"], idle["req_ipv4"], idle[`req_type{type="success"}`] = 2, 2, 2
	for range 12 {
		assert.Subset(t, collectSeries(t, collr), idle, "totals stay and poll statistics are 0 without new lines")
	}
}

func TestCollector_Collect_responses(t *testing.T) {
	tests := map[string]struct {
		statuses []string
		want     map[string]float64
	}{
		"success": {
			statuses: []string{"100", "200", "299", "304", "401", "429"},
			want:     map[string]float64{"success": 6, "redirect": 0, "bad": 0, "error": 0},
		},
		"redirect": {
			statuses: []string{"301", "399"},
			want:     map[string]float64{"success": 0, "redirect": 2, "bad": 0, "error": 0},
		},
		"bad": {
			statuses: []string{"400", "403", "499"},
			want:     map[string]float64{"success": 0, "redirect": 0, "bad": 3, "error": 0},
		},
		"error": {
			statuses: []string{"500", "599"},
			want:     map[string]float64{"success": 0, "redirect": 0, "bad": 0, "error": 2},
		},
		"no type": {
			statuses: []string{"600"},
			want:     map[string]float64{"success": 0, "redirect": 0, "bad": 0, "error": 0},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.LogType = logs.TypeJSON
			startLog(t, collr, `{"status":200}`+"\n")
			for _, status := range test.statuses {
				appendLog(t, collr, `{"status":`+status+"}\n")
			}

			series := collectSeries(t, collr)

			got := make(map[string]float64)
			for typ := range test.want {
				got[typ] = series[`req_type{type="`+typ+`"}`]
			}
			assert.Equal(t, test.want, got)
			assert.Equal(t, float64(len(test.statuses)), series["requests"])
			assert.Zero(t, series["req_unmatched"])
		})
	}
}

func TestCollector_Collect_histogram(t *testing.T) {
	// Bounds are in seconds. nginx logs seconds with a dot, Apache logs microseconds.
	tests := map[string]struct {
		bounds []float64
		time   string
		want   map[string]float64
	}{
		"below the first bound": {
			bounds: []float64{0.1, 0.5}, time: "0.050",
			want: map[string]float64{"0.1": 1, "0.5": 0, "+Inf": 0},
		},
		"seconds on a bound": {
			bounds: []float64{0.1, 0.57}, time: "0.570",
			want: map[string]float64{"0.1": 0, "0.57": 1, "+Inf": 0},
		},
		"microseconds on a bound": {
			bounds: []float64{0.1, 1.001}, time: "1001000",
			want: map[string]float64{"0.1": 0, "1.001": 1, "+Inf": 0},
		},
		"above the last bound": {
			bounds: []float64{0.1, 0.5}, time: "0.501",
			want: map[string]float64{"0.1": 0, "0.5": 0, "+Inf": 1},
		},
		"unsorted bounds with a duplicate": {
			bounds: []float64{0.5, 0.1, 0.5}, time: "0.200",
			want: map[string]float64{"0.1": 0, "0.5": 1, "+Inf": 0},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			line := strings.ReplaceAll(`{"request_time":"T","upstream_response_time":"T","time":"T"}`+"\n", "T", test.time)
			collr := New()
			collr.LogType = logs.TypeJSON
			collr.Histogram = test.bounds
			collr.CustomTimeFields = []customTimeField{{Name: "time", Histogram: test.bounds}}
			startLog(t, collr, line)
			appendLog(t, collr, line)

			series := collectSeries(t, collr)

			for _, name := range []string{"req_proc_time_hist", "upstream_resp_time_hist", "custom_time_field_0_time_hist"} {
				got := make(map[string]float64)
				for bound := range test.want {
					got[bound] = series[name+`_bucket{le="`+bound+`"}`]
				}
				assert.Equal(t, test.want, got, name)
			}
		})
	}
}

func TestCollector_Collect_customTimeUnits(t *testing.T) {
	const line = `{"time":"0.150"}` + "\n"
	collr := New()
	collr.LogType = logs.TypeJSON
	collr.CustomTimeFields = []customTimeField{{Name: "time", Histogram: []float64{0.1, 0.5}}}
	startLog(t, collr, line)
	appendLog(t, collr, line+`{"time":".200"}`+"\n"+`{"time":"50000"}`+"\n"+`{"time":"1.000"}`+"\n")

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		"custom_time_field_0_time_min":                    50000,
		"custom_time_field_0_time_max":                    1000000,
		"custom_time_field_0_time_avg":                    350000,
		`custom_time_field_0_time_hist_bucket{le="0.1"}`:  1,
		`custom_time_field_0_time_hist_bucket{le="0.5"}`:  2,
		`custom_time_field_0_time_hist_bucket{le="+Inf"}`: 1,
	}, "a time with a dot is in seconds, a whole number is in microseconds")
}

func TestCollector_Collect_sizesOver32Bits(t *testing.T) {
	collr := New()
	collr.LogType = logs.TypeJSON
	startLog(t, collr, `{"request_length":100,"bytes_sent":100}`+"\n")
	appendLog(t, collr, `{"request_length":5000000000,"bytes_sent":6000000000}`+"\n")

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		"requests":       1,
		"req_unmatched":  0,
		"bytes_received": 5_000_000_000,
		"bytes_sent":     6_000_000_000,
	})
}

func TestCollector_Collect_upgradedConnectionHasNoRequestTime(t *testing.T) {
	collr := New()
	collr.LogType = logs.TypeJSON
	startLog(t, collr, `{"status":200,"request_time":"0.100"}`+"\n")
	appendLog(t, collr, `{"status":200,"request_time":"0.100"}`+"\n"+`{"status":101,"request_time":"3600.000"}`+"\n")

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		"requests":          2,
		"req_proc_time_max": 100000,
	})
}

func TestCollector_Collect_sslFieldsAfterStart(t *testing.T) {
	collr := New()
	collr.LogType = logs.TypeJSON
	startLog(t, collr, `{"status":200}`+"\n")
	appendLog(t, collr, `{"status":200,"ssl_protocol":"TLSv1.3","ssl_cipher":"TLS_AES_256_GCM_SHA384"}`+"\n")

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		`req_ssl_proto{protocol="TLSv1.3"}`:                     1,
		`req_ssl_cipher_suite{cipher="TLS_AES_256_GCM_SHA384"}`: 1,
	})
}

func TestCollector_Collect_valuesThatAreNotFinite(t *testing.T) {
	const line = `{"request_time":"0.100","time":"100","size":"5"}` + "\n"
	collr := New()
	collr.LogType = logs.TypeJSON
	collr.CustomTimeFields = []customTimeField{{Name: "time", Histogram: []float64{1}}}
	collr.CustomNumericFields = []customNumericField{{Name: "size", Units: "bytes"}}
	startLog(t, collr, line)
	appendLog(t, collr, line+
		`{"time":"inf","size":"inf"}`+"\n"+
		`{"time":"nan","size":"nan"}`+"\n"+
		`{"time":"1.7e308"}`+"\n"+
		`{"size":"1.7e308"}`+"\n"+
		`{"size":"1.7e308"}`+"\n")

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		"requests":                          6,
		"custom_time_field_0_time_max":      100,
		"custom_time_field_0_time_hist_sum": 0.0001,
		"custom_numeric_field_0_value_min":  5,
		"custom_numeric_field_0_value_max":  1.7e308,
	})
}

func TestCollector_Collect_firstMatchingPattern(t *testing.T) {
	const line = `{"request":"GET /api/v1 HTTP/1.1","status":200,"request_time":"0.100","side":"dark side"}` + "\n"
	collr := New()
	collr.LogType = logs.TypeJSON
	collr.URLPatterns = []userPattern{{Name: "api", Match: "* /api/*"}, {Name: "any", Match: "* *"}}
	collr.CustomFields = []customField{
		{Name: "side", Patterns: []userPattern{{Name: "dark", Match: "* dark*"}, {Name: "any", Match: "* *"}}},
	}
	startLog(t, collr, line)
	appendLog(t, collr, line+`{"request":"POST / HTTP/1.1","status":404,"request_time":"0.200","side":"light"}`+"\n")

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		`req_url_ptn{pattern="api"}`:              1,
		`req_url_ptn{pattern="any"}`:              1,
		`url_pattern_0_req_method{method="GET"}`:  1,
		`url_pattern_0_resp_code{code="200"}`:     1,
		"url_pattern_0_req_proc_time_avg":         100000,
		`url_pattern_1_req_method{method="POST"}`: 1,
		`url_pattern_1_resp_code{code="404"}`:     1,
		"url_pattern_1_req_proc_time_avg":         200000,
		`custom_field_0_requests{pattern="dark"}`: 1,
		`custom_field_0_requests{pattern="any"}`:  1,
	})
}

func TestCollector_Collect_noURLPatternsWithoutURL(t *testing.T) {
	collr := New()
	collr.URLPatterns = []userPattern{{Name: "any", Match: "* *"}}
	startLog(t, collr, `192.0.2.1 - - [22/Mar/2009:09:30:31 +0100] "-" 400 0`+"\n")
	appendLog(t, collr, `192.0.2.1 - - [22/Mar/2009:09:30:31 +0100] "GET / HTTP/1.1" 200 100`+"\n")

	series := collectSeries(t, collr)

	assert.Equal(t, 1.0, series["requests"])
	assert.NotContains(t, series, `req_url_ptn{pattern="any"}`)
	assert.NotContains(t, series, `url_pattern_0_req_method{method="GET"}`)
	assert.NotContains(t, series, `url_pattern_0_resp_code{code="200"}`)
}

func TestCollector_Collect_chartsOfPatternsAndFields(t *testing.T) {
	const line = `{"request":"GET /api HTTP/1.1","status":200,"side":"dark","wait":"100","run":"200","size":"5"}` + "\n"
	collr := New()
	collr.LogType = logs.TypeJSON
	collr.URLPatterns = []userPattern{{Name: "api", Match: "* /api*"}}
	collr.CustomFields = []customField{{Name: "side", Patterns: []userPattern{{Name: "any", Match: "* *"}}}}
	collr.CustomTimeFields = []customTimeField{{Name: "wait"}, {Name: "run", Histogram: []float64{1}}}
	collr.CustomNumericFields = []customNumericField{{Name: "size", Units: "pages", Divisor: 10}}
	startLog(t, collr, line)
	appendLog(t, collr, line)

	type chart struct {
		title, family, context, units string
		priority, divisor             int
	}
	got := make(map[string]chart)
	for _, action := range collecttest.CollectPlan(t, collr, collecttest.NewChartEngine(t, collr)).Actions {
		if dim, ok := action.(chartengine.CreateDimensionAction); ok {
			meta := dim.ChartMeta
			got[dim.ChartID] = chart{meta.Title, meta.Family, meta.Context, meta.Units, meta.Priority, dim.Divisor}
		}
	}

	assert.Subset(t, got, map[string]chart{
		"url_pattern_api_responses_by_status_code": {
			"Responses By Status Code", "url ptn api", "web_log.url_pattern_status_code_responses", "responses/s", 70028, 1,
		},
		"custom_field_side_requests_by_pattern": {
			"Custom Field side Requests By Pattern", "custom field ptn", "web_log.custom_field_pattern_requests",
			"requests/s", 70024, 1,
		},
		"custom_time_field_wait_summary": {
			`Custom Time Field "wait" Summary`, "custom time field", "web_log.custom_time_field_summary",
			"milliseconds", 70025, 1000,
		},
		"custom_time_field_run_summary": {
			`Custom Time Field "run" Summary`, "custom time field", "web_log.custom_time_field_summary",
			"milliseconds", 70026, 1000,
		},
		"web_log_custom_time_field_histogram_run": {
			`Custom Time Field "run" Histogram`, "custom time field", "web_log.custom_time_field_histogram",
			"observations", 70027, 1,
		},
		"custom_numeric_field_size_summary": {
			"Custom Numeric Field Summary", "custom numeric fields", "web_log.custom_numeric_field_size_summary",
			"pages", 70029, 10,
		},
	})
}

func TestCollector_Collect_patternNamesKeepTheirCharts(t *testing.T) {
	const line = `{"request":"GET /api/v1 HTTP/1.1","request_time":"0.100"}` + "\n"
	collr := New()
	collr.LogType = logs.TypeJSON
	// Both names are the same after the characters of a metric name are normalized.
	collr.URLPatterns = []userPattern{{Name: "api.v1", Match: "* /api/*"}, {Name: "api_v1", Match: "* *"}}
	startLog(t, collr, line)
	appendLog(t, collr, line+`{"request":"GET / HTTP/1.1","request_time":"0.200"}`+"\n")

	plan := collecttest.CollectPlan(t, collr, collecttest.NewChartEngine(t, collr))

	got := make(map[string]int64)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		for _, value := range update.Values {
			got[update.ChartID+"/"+value.Name] = value.Int64
		}
	}
	assert.Subset(t, got, map[string]int64{
		"url_pattern_api.v1_request_processing_time/avg": 100000,
		"url_pattern_api_v1_request_processing_time/avg": 200000,
	})
}

func TestCollector_Collect_readErrors(t *testing.T) {
	const (
		line    = `{"status":200}` + "\n"
		badLine = "{bad\n"
	)
	tests := map[string]struct {
		appended string
		cancel   bool
		wantErr  string
		want     map[string]float64
	}{
		"error after some lines publishes them": {
			appended: line + badLine,
			want:     map[string]float64{"requests": 1},
		},
		"error before the first line": {
			appended: badLine + line,
			wantErr:  "json parse",
		},
		"canceled before the first line": {
			appended: line,
			cancel:   true,
			wantErr:  context.Canceled.Error(),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			collr := New()
			collr.LogType = logs.TypeJSON
			startLog(t, collr, line)
			appendLog(t, collr, test.appended)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if test.cancel {
				cancel()
			}
			store, ok := metrix.AsCycleManagedStore(collr.MetricStore())
			require.True(t, ok)
			store.CycleController().BeginCycle()

			err := collr.Collect(ctx)

			if test.wantErr != "" {
				store.CycleController().AbortCycle()
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, store.CycleController().CommitCycleSuccess())
			assert.Subset(t, readSeries(collr), test.want)
		})
	}
}

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// writeLog makes collr read a new log file with these lines.
func writeLog(t testing.TB, collr *Collector, lines string) {
	t.Helper()
	collr.Path = filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(collr.Path, []byte(lines), 0600))
	t.Cleanup(func() { collr.Cleanup(context.Background()) })
}

// startLog starts collr on a log with these lines. The collector takes the fields from them and does not count them.
func startLog(t testing.TB, collr *Collector, lines string) {
	t.Helper()
	writeLog(t, collr, lines)
	require.NoError(t, collr.Init(t.Context()))
	require.NoError(t, collr.Check(t.Context()))
}

func appendLog(t testing.TB, collr *Collector, lines string) {
	t.Helper()
	f, err := os.OpenFile(collr.Path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = f.WriteString(lines)
	require.NoError(t, err)
	require.NoError(t, f.Close())
}

func collectSeries(t testing.TB, collr *Collector) map[string]float64 {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(collr, metrix.ReadFlatten())
	require.NoError(t, err)
	return readSeries(collr)
}

// readSeries returns the last values by metric name and labels, without the label that only repeats the summary field.
func readSeries(collr *Collector) map[string]float64 {
	series := make(map[string]float64)
	collr.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		labels.Range(func(key, value string) bool {
			if key != metrix.MeasureSetFieldLabel {
				name += fmt.Sprintf("{%s=%q}", key, value)
			}
			return true
		})
		series[name] = value
	})
	return series
}
