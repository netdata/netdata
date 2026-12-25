// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// serverMetrics has a gauge for each charted statistic, with the name that Unbound gives it. Counters are gauges too:
// Unbound can reset them on each poll. The chart template sets their algorithms.
type serverMetrics struct {
	meter   metrix.SnapshotMeter
	server  statGauges
	total   statGauges
	threads map[string]statGauges // by thread, such as "thread0"
	dns     map[dnsStat]metrix.SnapshotGauge
}

type statGauges map[string]metrix.SnapshotGauge

func newServerMetrics(store metrix.CollectorStore) *serverMetrics {
	meter := store.Write().SnapshotMeter("")
	return &serverMetrics{
		meter:   meter,
		server:  newStatGauges(meter, "", serverStatNames),
		total:   newStatGauges(meter, "total.", threadStatNames),
		threads: make(map[string]statGauges),
		dns:     make(map[dnsStat]metrix.SnapshotGauge),
	}
}

func newStatGauges(meter metrix.SnapshotMeter, prefix string, names []string) statGauges {
	gauges := make(statGauges, len(names))
	for _, name := range names {
		gauges[name] = meter.Gauge(prefix + name)
	}
	return gauges
}

func (m *serverMetrics) hasThread(thread string) bool {
	_, ok := m.threads[thread]
	return ok
}

func (m *serverMetrics) addThread(thread string) {
	m.threads[thread] = newStatGauges(m.meter, thread+".", threadStatNames)
}

func (m *serverMetrics) write(stats *serverStats) {
	m.server.write(stats.server)
	m.total.write(stats.total)
	for thread, gauges := range m.threads {
		gauges.write(stats.threads[thread])
	}
	m.writeDNS(stats.dns)
}

func (m *serverMetrics) writeDNS(stats map[dnsStat]float64) {
	// Extended statistics always have the common response codes. Without them, all counts are unknown.
	if len(stats) == 0 {
		return
	}
	for stat := range stats {
		if _, ok := m.dns[stat]; !ok {
			meter := m.meter.WithLabels(metrix.Label{
				Key:   "name",
				Value: stat.value,
			})
			m.dns[stat] = meter.Gauge(stat.name)
		}
	}
	// Unbound omits other counts while they are zero.
	for stat, gauge := range m.dns {
		gauge.Observe(stats[stat])
	}
}

// write leaves a gap for each statistic that Unbound does not report.
func (g statGauges) write(stats map[string]float64) {
	for name, value := range stats {
		g[name].Observe(value)
	}
}
