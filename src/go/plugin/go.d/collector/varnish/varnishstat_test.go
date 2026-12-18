// SPDX-License-Identifier: GPL-3.0-or-later

package varnish

import (
	"maps"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseVarnishstat(t *testing.T) {
	tests := map[string]struct {
		output string
		want   map[string]map[string]float64 // only the fields the output has
	}{
		"global fields": {
			output: `
MGT.uptime                33833         1.00 Management process uptime
MGT.child_start               3         0.00 Child process started
MGT.child_died                2         0.00 Child process died (signal)
MGT.child_panic               1         0.00 Child process panic
MAIN.uptime               33834         1.00 Child process uptime
MAIN.threads                200          .   Total number of threads
`,
			want: map[string]map[string]float64{
				"MGT":  {"uptime": 33833, "child_start": 3, "child_died": 2, "child_panic": 1},
				"MAIN": {"uptime": 33834, "threads": 200},
			},
		},
		"storages of every type": {
			output: `
SMA.s0.g_space        268435456          .   Bytes available
SMF.disk.g_bytes             10          .   Bytes outstanding
MSE.mse.g_alloc               2          .   Allocations outstanding
`,
			want: map[string]map[string]float64{
				"SMA.s0":   {"g_space": 268435456},
				"SMF.disk": {"g_bytes": 10},
				"MSE.mse":  {"g_alloc": 2},
			},
		},
		"backends of several VCLs": {
			output: `
VBE.boot.default.bereq_hdrbytes            5214         0.15 Request header bytes
VBE.reload_20261218.default.bereq_hdrbytes    8         0.00 Request header bytes
VBE.boot.api.beresp_bodybytes              1170         0.03 Response body bytes
`,
			want: map[string]map[string]float64{
				"boot.default":            {"bereq_hdrbytes": 5214},
				"reload_20261218.default": {"bereq_hdrbytes": 8},
				"boot.api":                {"beresp_bodybytes": 1170},
			},
		},
		"repeated statistic": {
			output: `
MAIN.cache_hit 17 0.00 Cache hits
MAIN.cache_hit 23 0.00 Cache hits
`,
			want: map[string]map[string]float64{
				"MAIN": {"cache_hit": 23},
			},
		},
		"lines that are skipped": {
			output: `
MAIN.threads 123 .
MAIN.cache_miss invalid 0.00 Cache misses
MAIN.cache_hitpass 9223372036854775808 0.00 Cache hits for pass
MAIN.sess_fail 22 0.00 Session accept failures
SMA.s1.c_req 1 . Allocator requests
VBE.boot.default(127.0.0.1,,81).bereq_hdrbytes 1 . Request header bytes
VBE.boot.default.extra.bereq_hdrbytes 1 . Request header bytes
VBE.boot.bereq_hdrbytes 1 . Request header bytes
LCK.backend.creat 1 0.00 Created locks
uptime 1 0.00 Uptime
MAIN.client_req 4 0.00 Good client requests received
`,
			want: map[string]map[string]float64{
				"MAIN": {"client_req": 4},
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := parseVarnishstat([]byte(test.output))
			require.NoError(t, err)

			assert.Equal(t, test.want, availableFields(s))
		})
	}
}

func TestParseVarnishstat_NoKnownStatistics(t *testing.T) {
	for name, output := range map[string]string{
		"empty":   "",
		"unknown": "MAIN.sess_fail 22 0.00 Session accept failures\n",
		"error":   "Could not get hold of varnishd, is it running?\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseVarnishstat([]byte(output))

			assert.ErrorIs(t, err, errNoStats)
		})
	}
}

// availableFields returns the fields that have a value, by group: MAIN, MGT, the backend or the storage.
func availableFields(s *stats) map[string]map[string]float64 {
	groups := map[string]fieldValues{
		"MAIN": s.main,
		"MGT":  s.mgt,
	}
	maps.Copy(groups, s.backends)
	maps.Copy(groups, s.storages)

	available := make(map[string]map[string]float64)
	for group, values := range groups {
		for field, value := range values {
			if math.IsNaN(value) {
				continue
			}
			if available[group] == nil {
				available[group] = make(map[string]float64)
			}
			available[group][field] = value
		}
	}
	return available
}
