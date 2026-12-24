// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func TestCollector_CephRGWAccessLogParsesTotalTimeMilliseconds(t *testing.T) {
	record := []byte(`{"remote_addr":"192.0.2.10","uri":"GET /bucket/object HTTP/1.1","http_status":"200",` +
		`"bytes_sent":"1024","total_time":"17"}` + "\n")

	cfg := Config{
		ParserConfig: logs.ParserConfig{
			LogType: logs.TypeJSON,
			JSON: logs.JSONConfig{
				Mapping: map[string]string{
					"remote_addr": "remote_addr",
					"uri":         "request",
					"http_status": "status",
					"bytes_sent":  "bytes_sent",
					"total_time":  "total_time",
				},
			},
		},
		CustomNumericFields: []customNumericField{{Name: "total_time", Units: "milliseconds"}},
		Path:                "testdata/ceph_rgw_access.json",
		ExcludePath:         "*.gz",
	}
	collr := New()
	collr.Config = cfg
	startLog(t, collr, string(readFile(t, cfg.Path)))
	appendLog(t, collr, string(record))

	assert.Subset(t, collectSeries(t, collr), map[string]float64{
		"custom_numeric_field_0_value_min": 17,
		"custom_numeric_field_0_value_max": 17,
		"custom_numeric_field_0_value_avg": 17,
	})
}
