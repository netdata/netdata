// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// writeVariable writes a stats_mysql_global or stats_memory_metrics row when its variable is charted.
func (m *metrics) writeVariable(r row) {
	name := r["Variable_Name"]
	if g := m.variableGauges[name]; g != nil {
		g.Observe(number(r["Variable_Value"]))
	} else if c := m.variableCounters[name]; c != nil {
		c.ObserveTotal(number(r["Variable_Value"]))
	}
}

// writeCommand writes a stats_mysql_commands_counters row. A row without every known column is skipped.
func (m *metrics) writeCommand(r row) {
	var values [len(commandColumns)]metrix.SampleValue
	for i, column := range commandColumns {
		v, ok := r[column]
		if !ok {
			return
		}
		values[i] = number(v)
	}
	m.commands.WithLabelValues(r["Command"]).ObserveTotalPoint(metrix.MeasureSetPoint{
		Values: values[:],
	})
}

// writeUser writes a stats_mysql_users row.
func (m *metrics) writeUser(r row) {
	used, ok := r["frontend_connections"]
	if !ok {
		return
	}
	// One slice for every observation of the row: a variadic argument per call would allocate each time.
	labels := []metrix.LabelSet{m.meter.LabelSet(metrix.Label{
		Key:   "user",
		Value: r["username"],
	})}
	count := parseInt(used)
	m.userConnections.Observe(float64(count), labels...)
	if limit, ok := r["frontend_max_connections"]; ok {
		m.userUtilization.Observe(float64(calcPercentage(count, parseInt(limit))), labels...)
	}
}

// backendStatusCounts counts the backends of a hostgroup in each of backendStatuses.
type backendStatusCounts [len(backendStatuses)]metrix.SampleValue

// writeBackend writes a stats_mysql_connection_pool row and counts its status for its hostgroup.
func (m *metrics) writeBackend(r row, hostgroups map[string]*backendStatusCounts) {
	// The hostgroup column is "hostgroup" or "hg".
	hg := r["hostgroup"]
	if hg == "" {
		hg = r["hg"]
	}
	labels := []metrix.LabelSet{m.meter.LabelSet(
		metrix.Label{
			Key:   "hostgroup",
			Value: hg,
		},
		metrix.Label{
			Key:   "host",
			Value: r["srv_host"],
		},
		metrix.Label{
			Key:   "port",
			Value: r["srv_port"],
		},
	)}

	counts := hostgroups[hg]
	if counts == nil {
		counts = &backendStatusCounts{}
		hostgroups[hg] = counts
	}
	if status, ok := r["status"]; ok {
		status = strings.ToLower(status)
		var p metrix.StateSetPoint
		for i, state := range backendStatuses {
			if status == state {
				counts[i]++
				p.States = map[string]bool{state: true}
				break
			}
		}
		m.backendStatus.ObserveStateSet(p, labels...)
	}

	if v, ok := r["ConnFree"]; ok {
		m.backendFree.Observe(number(v), labels...)
	}
	if v, ok := r["ConnUsed"]; ok {
		m.backendUsed.Observe(number(v), labels...)
	}
	if v, ok := r["ConnOK"]; ok {
		m.backendOK.ObserveTotal(number(v), labels...)
	}
	if v, ok := r["ConnERR"]; ok {
		m.backendErr.ObserveTotal(number(v), labels...)
	}
	if v, ok := r["Queries"]; ok {
		m.backendQueries.ObserveTotal(number(v), labels...)
	}
	if v, ok := r["Bytes_data_sent"]; ok {
		m.backendSent.ObserveTotal(number(v), labels...)
	}
	if v, ok := r["Bytes_data_recv"]; ok {
		m.backendRecv.ObserveTotal(number(v), labels...)
	}
	if v, ok := r["Latency_us"]; ok {
		m.backendLatency.Observe(number(v), labels...)
	}
}

// writeHostgroups writes the backend status counts of every hostgroup seen in this collection.
func (m *metrics) writeHostgroups(hostgroups map[string]*backendStatusCounts) {
	for hg, counts := range hostgroups {
		labels := m.meter.LabelSet(metrix.Label{
			Key:   "hostgroup",
			Value: hg,
		})
		m.hostgroupBackends.ObservePoint(metrix.MeasureSetPoint{
			Values: counts[:],
		}, labels)
	}
}

func number(s string) float64 { return float64(parseInt(s)) }

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// calcPercentage returns a whole percentage, and zero for a zero limit.
func calcPercentage(value, total int64) int64 {
	if total == 0 {
		return 0
	}
	v := value * 100 / total
	if v < 0 {
		return -v
	}
	return v
}
