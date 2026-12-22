// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package nsd

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseStats(t *testing.T) {
	tests := map[string]struct {
		output string
		want   map[string]float64 // the fields the output has, by metric name
	}{
		"every group": {
			output: `
num.queries=17
num.type.A=5
num.type.TYPE252=1
num.opcode.NOTIFY=2
num.class.CH=3
num.rcode.NXDOMAIN=4
zone.master=1
size.db.mem=2376
time.boot=556.488415
`,
			want: map[string]float64{
				"server_num_queries":    17,
				"query_type_A":          5,
				"query_type_TYPE252":    1,
				"query_opcode_NOTIFY":   2,
				"query_class_CH":        3,
				"answer_rcode_NXDOMAIN": 4,
				"server_zone_master":    1,
				"server_size_db_mem":    2376,
				"server_time_boot":      556.488415,
			},
		},
		"repeated statistic": {
			output: `
num.queries=17
num.queries=23
`,
			want: map[string]float64{
				"server_num_queries": 23,
			},
		},
		"lines that are skipped": {
			output: `
warning: control-enable is 'no' in the config file.
server0.queries=1
example.num.queries=2
example.num.type.A=3
num.type.TYPE65=4
num.edns=5
num.udp=invalid
num.tcp=
size.db.mem=+Inf
time.boot=NaN
num.dropped=6
`,
			want: map[string]float64{
				"server_num_dropped": 6,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s, err := parseStats([]byte(test.output))
			require.NoError(t, err)

			assert.Equal(t, test.want, reportedFields(s))
		})
	}
}

func TestParseStats_NoKnownStatistics(t *testing.T) {
	for name, output := range map[string]string{
		"empty":   "",
		"unknown": "server0.queries=1\n",
		"invalid": "num.queries=invalid\n",
		"error":   "error no stats enabled at compile time\n",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseStats([]byte(output))

			assert.ErrorIs(t, err, errNoStats)
		})
	}
}

// reportedFields returns the fields that have a value, by metric name. It leaves out the zeros of the types, opcodes,
// classes and response codes, which can stand for a field the reply does not have.
func reportedFields(s *stats) map[string]float64 {
	reported := make(map[string]float64)
	for metric, values := range map[string]fieldValues{
		"query_type":   s.queryTypes,
		"query_opcode": s.queryOpcodes,
		"query_class":  s.queryClasses,
		"answer_rcode": s.answerRcodes,
	} {
		for field, value := range values {
			if value != 0 {
				reported[metric+"_"+field] = value
			}
		}
	}
	for field, value := range s.server {
		if !math.IsNaN(value) {
			reported["server_"+field] = value
		}
	}
	return reported
}
