// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Field names follow Unbound's remote-control statistics. A missing field is a gap even on the first poll.
// Snapshot gauge measure sets support this for optional counters too. The template supplies their rate algorithms.
var workerFields = []string{
	"num.queries", "num.queries_ip_ratelimited", "num.cachehits", "num.cachemiss", "num.prefetch", "num.expired", "num.zero_ttl",
	"num.recursivereplies", "num.dnscrypt.crypted", "num.dnscrypt.cert", "num.dnscrypt.cleartext", "num.dnscrypt.malformed",
	"requestlist.avg", "requestlist.max", "requestlist.overwritten", "requestlist.exceeded",
	"requestlist.current.all", "requestlist.current.user", "recursion.time.avg", "recursion.time.median", "tcpusage",
}

var extendedFields = []string{
	"mem.cache.message", "mem.cache.rrset", "mem.cache.dnscrypt_nonce", "mem.cache.dnscrypt_shared_secret",
	"mem.mod.iterator", "mem.mod.respip", "mem.mod.validator", "mem.mod.subnet", "mem.mod.ipsecmod", "mem.streamwait",
	"infra.cache.count", "key.cache.count", "msg.cache.count", "rrset.cache.count", "dnscrypt_nonce.cache.count",
	"dnscrypt_shared_secret.cache.count", "num.query.flags.QR", "num.query.flags.AA", "num.query.flags.TC",
	"num.query.flags.RD", "num.query.flags.RA", "num.query.flags.Z", "num.query.flags.AD", "num.query.flags.CD",
}

type metrics struct {
	meter      metrix.SnapshotMeter
	total      metrix.SnapshotMeasureSetGauge
	threads    map[string]metrix.SnapshotMeasureSetGauge
	uptime     metrix.SnapshotMeasureSetGauge
	extended   metrix.SnapshotMeasureSetGauge
	categories map[category]metrix.SnapshotMeasureSetGauge
}

func newMetrics(store metrix.CollectorStore) *metrics {
	meter := store.Write().SnapshotMeter("")
	return &metrics{
		meter:      meter,
		total:      meter.MeasureSetGauge("total", withFields(workerFields)),
		threads:    make(map[string]metrix.SnapshotMeasureSetGauge),
		uptime:     meter.MeasureSetGauge("uptime", metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "seconds"})),
		extended:   meter.MeasureSetGauge("extended", withFields(extendedFields)),
		categories: make(map[category]metrix.SnapshotMeasureSetGauge),
	}
}

func withFields(names []string) metrix.InstrumentOption {
	specs := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		specs[i].Name = name
	}
	return metrix.WithMeasureSetFields(specs...)
}

func (m *metrics) addThread(name string) {
	m.threads[name] = m.meter.MeasureSetGauge(name, withFields(workerFields))
}

func (m *metrics) addCategory(key category) {
	if m.categories[key] == nil {
		meter := m.meter.WithLabels(metrix.Label{Key: "name", Value: key.name})
		m.categories[key] = meter.MeasureSetGauge(key.metric, metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{Name: "count"}))
	}
}

func (c *Collector) writeStats(s *statistics) {
	misses := s.total["num.cachemiss"]
	idle := c.Cumulative && misses == c.prevCacheMiss
	c.prevCacheMiss = misses
	m := c.metrics
	m.total.ObserveFields(s.total.workerValues(idle))
	m.uptime.ObservePoint(metrix.MeasureSetPoint{Values: []float64{s.uptime}})
	for name, instrument := range m.threads {
		instrument.ObserveFields(s.threads[name].workerValues(idle))
	}
	if !c.extended {
		return
	}
	m.extended.ObserveFields(s.extended)

	// Unbound omits zero counts for sparse DNS categories. In cumulative mode a missing total is unknown.
	for key, instrument := range m.categories {
		value, ok := s.categories[key]
		if !ok && c.Cumulative {
			value = math.NaN()
		}
		instrument.ObservePoint(metrix.MeasureSetPoint{Values: []float64{value}})
	}
}

// With cumulative statistics Unbound keeps reporting the last averages until another cache miss.
func (f fields) workerValues(idle bool) fields {
	if f == nil {
		return newFields(workerFields)
	}
	if idle {
		for _, name := range []string{"requestlist.avg", "recursion.time.avg", "recursion.time.median"} {
			if !math.IsNaN(f[name]) {
				f[name] = 0
			}
		}
	}
	return f
}
