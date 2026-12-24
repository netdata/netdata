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

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		log     string
		setup   func(*Collector)
		wantErr string
	}{
		"native format": {
			log:   string(readFile(t, "testdata/access.log")),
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
			log:     string(readFile(t, "testdata/unknown.log")),
			setup:   func(*Collector) {},
			wantErr: "cannot parse the last lines of",
		},
		"format without known fields": {
			log:     string(readFile(t, "testdata/access.log")),
			setup:   func(c *Collector) { c.CSV.Format = "$one $two" },
			wantErr: "create parser (log_type 'csv')",
		},
		"mapping without known fields": {
			log:     `{"code":"TCP_HIT"}` + "\n",
			setup:   func(c *Collector) { c.LogType = logs.TypeJSON },
			wantErr: errEmptyLine.Error(),
		},
		"text in the place of the client address": {
			log: `{"client_address":"not an address"}` + "\n",
			setup: func(c *Collector) {
				c.LogType = logs.TypeJSON
			},
			wantErr: errBadClientAddr.Error(),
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

	appendLog(t, collr, string(readFile(t, "testdata/access.log")))

	require.NoError(t, collr.Check(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	collr := New()

	assert.NotPanics(t, func() { collr.Cleanup(t.Context()) })
	assert.NotPanics(t, func() { collr.Cleanup(t.Context()) })
}

func TestCollector_Collect(t *testing.T) {
	log := string(readFile(t, "testdata/access.log"))
	collr := New()
	startLog(t, collr, log)
	appendLog(t, collr, log)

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
		"http_resp_0xx":                                              51,
		"http_resp_1xx":                                              45,
		"http_resp_2xx":                                              62,
		"http_resp_3xx":                                              120,
		"http_resp_4xx":                                              112,
		"http_resp_5xx":                                              46,
		"http_resp_6xx":                                              48,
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
		`req_type{type="bad"}`:                                       56,
		`req_type{type="error"}`:                                     94,
		`req_type{type="redirect"}`:                                  58,
		`req_type{type="success"}`:                                   276,
		"requests":                                                   500,
		"resp_time_avg":                                              3015931,
		"resp_time_max":                                              4988000,
		"resp_time_min":                                              1002000,
		`server_address{address="2001:db8:2ce:a"}`:                   79,
		`server_address{address="2001:db8:2ce:b"}`:                   89,
		`server_address{address="203.0.113.100"}`:                    67,
		`server_address{address="203.0.113.200"}`:                    70,
		`server_address{address="content-gateway"}`:                  87,
		"uniq_clients":                                               5,
		"unmatched":                                                  16,
	}
	assert.Equal(t, want, collectSeries(t, collr))
	collecttest.AssertChartCoverage(t, collr, collecttest.ChartCoverageExpectation{})

	// Totals stay in a poll without new lines, and values of one poll become zero.
	want["uniq_clients"] = 0
	want["resp_time_min"] = 0
	want["resp_time_max"] = 0
	want["resp_time_avg"] = 0
	assert.Equal(t, want, collectSeries(t, collr))
}

func TestCollector_Collect_fieldsAppearLater(t *testing.T) {
	collr := New()
	collr.LogType = logs.TypeJSON
	startLog(t, collr, `{"req_method":"GET"}`+"\n")

	want := map[string]float64{
		"requests":  0,
		"unmatched": 0,
	}
	assert.Equal(t, want, collectSeries(t, collr))

	appendLog(t, collr, `{"client_address":"192.0.2.1","http_code":200,"resp_size":100,"resp_time":3,"server_address":"192.0.2.20"}`+"\n")

	want = map[string]float64{
		"requests":                             1,
		"unmatched":                            0,
		"bytes_sent":                           100,
		"uniq_clients":                         1,
		"resp_time_min":                        3000,
		"resp_time_max":                        3000,
		"resp_time_avg":                        3000,
		`server_address{address="192.0.2.20"}`: 1,
		`http_resp_code{code="200"}`:           1,
		"http_resp_0xx":                        0,
		"http_resp_1xx":                        0,
		"http_resp_2xx":                        1,
		"http_resp_3xx":                        0,
		"http_resp_4xx":                        0,
		"http_resp_5xx":                        0,
		"http_resp_6xx":                        0,
		`req_type{type="success"}`:             1,
		`req_type{type="bad"}`:                 0,
		`req_type{type="redirect"}`:            0,
		`req_type{type="error"}`:               0,
	}
	assert.Equal(t, want, collectSeries(t, collr))
}

func TestCollector_Collect_afterReadError(t *testing.T) {
	const line = `{"resp_time":12}` + "\n"
	const badLine = "{bad\n"

	collr := New()
	collr.LogType = logs.TypeJSON
	startLog(t, collr, line)

	appendLog(t, collr, line+badLine)
	assert.Equal(t, 1.0, collectSeries(t, collr)["requests"], "a line before the error counts")

	appendLog(t, collr, badLine+line)
	_, err := collecttest.CollectScalarSeries(collr, metrix.ReadFlatten())
	require.ErrorContains(t, err, "json parse")

	want := map[string]float64{
		"requests":      2,
		"unmatched":     0,
		"resp_time_min": 12000,
		"resp_time_max": 12000,
		"resp_time_avg": 12000,
	}
	assert.Equal(t, want, collectSeries(t, collr), "the next collection continues after the bad line")
}

func TestCollector_Collect_stopsWhenCanceled(t *testing.T) {
	collr := New()
	startLog(t, collr, string(readFile(t, "testdata/access.log")))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	assert.ErrorIs(t, collr.Collect(ctx), context.Canceled)
}

func readFile(t testing.TB, path string) []byte {
	t.Helper()

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

// writeLog creates a log file and sets it as the path of the collector.
func writeLog(t testing.TB, collr *Collector, lines string) {
	t.Helper()

	collr.Path = filepath.Join(t.TempDir(), "access.log")
	require.NoError(t, os.WriteFile(collr.Path, []byte(lines), 0600))
	t.Cleanup(func() { collr.Cleanup(context.Background()) })
}

// startLog starts the collector on a log that already has lines.
func startLog(t testing.TB, collr *Collector, lines string) {
	t.Helper()

	writeLog(t, collr, lines)
	require.NoError(t, collr.Init(t.Context()))
	require.NoError(t, collr.Check(t.Context()))
}

func appendLog(t testing.TB, collr *Collector, lines string) {
	t.Helper()

	file, err := os.OpenFile(collr.Path, os.O_APPEND|os.O_WRONLY, 0600)
	require.NoError(t, err)
	_, err = file.WriteString(lines)
	require.NoError(t, err)
	require.NoError(t, file.Close())
}

// collectSeries returns the metrics after one collection, without the label that repeats the measure field.
func collectSeries(t testing.TB, collr *Collector) map[string]float64 {
	t.Helper()

	series, err := collecttest.CollectScalarSeries(collr, metrix.ReadFlatten())
	require.NoError(t, err)
	for _, field := range []string{"min", "max", "avg"} {
		name := "resp_time_" + field
		key := name + `{measure_field="` + field + `"}`
		if value, ok := series[key]; ok {
			delete(series, key)
			series[name] = value
		}
	}
	return series
}
