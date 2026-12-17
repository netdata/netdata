// SPDX-License-Identifier: GPL-3.0-or-later

package cockroachdb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_CalculatedMetrics(t *testing.T) {
	tests := map[string]struct {
		metrics string
		want    map[string]float64
	}{
		"stores are summed before ratios are calculated": {
			metrics: `
capacity{store="1"} 150
capacity{store="2"} 250
capacity_available{store="1"} 50
capacity_available{store="2"} 100
capacity_used{store="1"} 10
capacity_used{store="2"} 40
rocksdb_block_cache_hits{store="1"} 10
rocksdb_block_cache_hits{store="2"} 20
rocksdb_block_cache_misses{store="1"} 10
rocksdb_block_cache_misses{store="2"} 0
replicas{store="1"} 2
replicas{store="2"} 8
replicas_quiescent{store="1"} 1
replicas_quiescent{store="2"} 2
`,
			want: map[string]float64{
				"capacity":                     400,
				"capacity_available":           150,
				"capacity_used":                50,
				"capacity_usable":              200,
				"capacity_usable_used_percent": 25 * precision,
				"capacity_unusable":            200,
				"capacity_used_percent":        62.5 * precision,
				"rocksdb_block_cache_hits":     30,
				"rocksdb_block_cache_misses":   10,
				"rocksdb_block_cache_hit_rate": 75 * precision,
				"replicas":                     10,
				"replicas_quiescent":           3,
				"replicas_active":              7,
			},
		},
		"decimals are kept": {
			metrics: `
sys_cpu_user_percent 0.29
rebalancing_queriespersecond{store="1"} 0.01
rebalancing_queriespersecond{store="2"} 0.02
`,
			want: map[string]float64{
				"sys_cpu_user_percent":         29 * precision,
				"rebalancing_queriespersecond": 0.03 * precision,
			},
		},
		"nothing was read or stored yet": {
			metrics: `
capacity 0
capacity_available 0
capacity_used 0
rocksdb_block_cache_hits 0
rocksdb_block_cache_misses 0
`,
			want: map[string]float64{
				"capacity":                     0,
				"capacity_available":           0,
				"capacity_used":                0,
				"capacity_usable":              0,
				"capacity_usable_used_percent": 0,
				"capacity_unusable":            0,
				"capacity_used_percent":        0,
				"rocksdb_block_cache_hits":     0,
				"rocksdb_block_cache_misses":   0,
				"rocksdb_block_cache_hit_rate": 0,
			},
		},
		"total capacity is missing": {
			metrics: `
capacity_available 12
capacity_used 4
`,
			want: map[string]float64{
				"capacity_available":           12,
				"capacity_used":                4,
				"capacity_usable":              16,
				"capacity_usable_used_percent": 25 * precision,
			},
		},
		"one part of a calculation is missing": {
			metrics: `
capacity 100
capacity_used 10
rocksdb_block_cache_hits 5
replicas_quiescent 3
`,
			want: map[string]float64{
				"capacity":                 100,
				"capacity_used":            10,
				"rocksdb_block_cache_hits": 5,
				"replicas_quiescent":       3,
			},
		},
		"values that are not finite are skipped": {
			metrics: `
sys_uptime 100
sys_cpu_user_percent NaN
sys_cpu_sys_percent 1e307
rocksdb_block_cache_hits{store="1"} 8
rocksdb_block_cache_hits{store="2"} +Inf
rocksdb_block_cache_misses 2
replicas 4
replicas_quiescent -Inf
sys_host_net_recv_bytes{node="1"} 1e308
sys_host_net_recv_bytes{node="2"} 1e308
`,
			want: map[string]float64{
				"sys_uptime":                 100,
				"rocksdb_block_cache_misses": 2,
				"replicas":                   4,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, marker+test.metrics)

			got, err := collecttest.CollectScalarSeries(c)

			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}
