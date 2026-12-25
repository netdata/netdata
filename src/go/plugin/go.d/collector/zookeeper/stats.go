// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"math"
	"slices"
	"strconv"
	"strings"
)

const statPrefix = "zk_"

// The charted statistics, by their names in the reply to mntr. The metrics have the same names.
// Which statistics ZooKeeper sends depends on its version and operating system.

const serverStateStat = "zk_server_state"

// serverStates are the values of the server state that the chart shows.
var serverStates = []string{"leader", "follower", "observer", "standalone"}

// counterStats grow from the start of ZooKeeper, or from its last statistics reset. The charts show their rates.
var counterStats = []string{
	"zk_stale_requests",
	"zk_stale_requests_dropped",
	"zk_connection_drop_count",
	"zk_connection_rejected",
	"zk_auth_failed_count",
	"zk_throttled_ops",
	"zk_packets_received",
	"zk_packets_sent",
}

var gaugeStats = []string{
	"zk_outstanding_requests",
	"zk_num_alive_connections",
	"zk_global_sessions",
	"zk_open_file_descriptor_count",
	"zk_max_file_descriptor_count",
	"zk_znode_count",
	"zk_ephemerals_count",
	"zk_watch_count",
	"zk_approximate_data_size", // in bytes
	"zk_uptime",                // in milliseconds
}

// latencyStats are gauges in milliseconds. The average has a fractional part.
var latencyStats = []string{
	"zk_min_latency",
	"zk_avg_latency",
	"zk_max_latency",
}

// serverStats has the charted statistics of one reply.
type serverStats struct {
	state  string
	values map[string]float64
}

func (s *serverStats) empty() bool {
	return s.state == "" && len(s.values) == 0
}

// addLine adds the statistic on a "name<TAB>value" line if the charts show it. It skips a value that is not a finite
// number, which the metric store rejects.
func (s *serverStats) addLine(line string) {
	name, text, _ := strings.Cut(line, "\t")

	switch {
	case name == serverStateStat:
		s.state = text
	case slices.Contains(counterStats, name), slices.Contains(gaugeStats, name), slices.Contains(latencyStats, name):
		// With the Prometheus metrics provider, ZooKeeper sends all numbers as decimals, such as 1.3592416E7.
		value, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			return
		}
		s.values[name] = value
	}
}
