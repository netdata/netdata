// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) writeVariable(r row) {
	name := r["Variable_Name"]
	if g := m.gauges[name]; g != nil {
		g.Observe(number(r["Variable_Value"]))
	} else if c := m.counters[name]; c != nil {
		c.ObserveTotal(number(r["Variable_Value"]))
	}
}

func (m *metrics) writeCommand(r row) {
	command := r["Command"]
	// Declare and populate fields from the same column list, independent of SQL column order.
	var values [len(commandColumns)]metrix.SampleValue
	for i, column := range commandColumns {
		v, ok := r[column]
		if !ok {
			return
		}
		values[i] = number(v)
	}
	m.commands.WithLabelValues(command).ObserveTotalPoint(metrix.MeasureSetPoint{Values: values[:]})
}

func (m *metrics) writeUser(r row) {
	labels := []metrix.LabelSet{m.meter.LabelSet(metrix.Label{Key: "user", Value: r["username"]})}
	used, ok := r["frontend_connections"]
	if !ok {
		return
	}
	count := parseInt(used)
	m.userConnections.Observe(float64(count), labels...)
	if limit, ok := r["frontend_max_connections"]; ok {
		m.userUtilization.Observe(float64(calcPercentage(count, parseInt(limit))), labels...)
	}
}

type statusCounts [len(backendStatuses)]metrix.SampleValue

func (m *metrics) writeBackend(r row, groups map[string]*statusCounts) {
	hg := r["hostgroup"]
	if hg == "" {
		hg = r["hg"]
	}
	labels := []metrix.LabelSet{m.meter.LabelSet(
		metrix.Label{Key: "hostgroup", Value: hg},
		metrix.Label{Key: "host", Value: r["srv_host"]},
		metrix.Label{Key: "port", Value: r["srv_port"]},
	)}
	counts := groups[hg]
	if counts == nil {
		counts = &statusCounts{}
		groups[hg] = counts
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

func (m *metrics) writeHostgroups(groups map[string]*statusCounts) {
	for group, counts := range groups {
		labels := m.meter.LabelSet(metrix.Label{Key: "hostgroup", Value: group})
		m.hostgroupBackends.ObservePoint(metrix.MeasureSetPoint{Values: counts[:]}, labels)
	}
}

func number(s string) float64 { return float64(parseInt(s)) }

func parseInt(s string) int64 {
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// Preserve whole percentages and the zero reading for a zero connection limit.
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
