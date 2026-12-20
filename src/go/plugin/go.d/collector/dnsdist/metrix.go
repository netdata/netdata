// SPDX-License-Identifier: GPL-3.0-or-later

package dnsdist

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	queries             metrix.SnapshotCounter
	rdQueries           metrix.SnapshotCounter
	emptyQueries        metrix.SnapshotCounter
	ruleDrop            metrix.SnapshotCounter
	dynBlocked          metrix.SnapshotCounter
	noPolicy            metrix.SnapshotCounter
	noncompliantQueries metrix.SnapshotCounter

	aclDrops metrix.SnapshotCounter

	selfAnswered  metrix.SnapshotCounter
	ruleNXDomain  metrix.SnapshotCounter
	ruleRefused   metrix.SnapshotCounter
	truncFailures metrix.SnapshotCounter

	responses             metrix.SnapshotCounter
	downstreamSendErrors  metrix.SnapshotCounter
	downstreamTimeouts    metrix.SnapshotCounter
	servfailResponses     metrix.SnapshotCounter
	noncompliantResponses metrix.SnapshotCounter

	cacheHits   metrix.SnapshotCounter
	cacheMisses metrix.SnapshotCounter

	cpuSysMsec      metrix.SnapshotCounter
	cpuUserMsec     metrix.SnapshotCounter
	realMemoryUsage metrix.SnapshotGauge

	latency0To1      metrix.SnapshotCounter
	latency1To10     metrix.SnapshotCounter
	latency10To50    metrix.SnapshotCounter
	latency50To100   metrix.SnapshotCounter
	latency100To1000 metrix.SnapshotCounter
	latencySlow      metrix.SnapshotCounter

	latencyAvg100     metrix.SnapshotGauge
	latencyAvg1000    metrix.SnapshotGauge
	latencyAvg10000   metrix.SnapshotGauge
	latencyAvg1000000 metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		queries:             meter.Counter("queries_total"),
		rdQueries:           meter.Counter("rdqueries_total"),
		emptyQueries:        meter.Counter("empty_queries_total"),
		ruleDrop:            meter.Counter("rule_drop_total"),
		dynBlocked:          meter.Counter("dyn_blocked_total"),
		noPolicy:            meter.Counter("no_policy_total"),
		noncompliantQueries: meter.Counter("noncompliant_queries_total"),

		aclDrops: meter.Counter("acl_drops_total"),

		selfAnswered:  meter.Counter("self_answered_total"),
		ruleNXDomain:  meter.Counter("rule_nxdomain_total"),
		ruleRefused:   meter.Counter("rule_refused_total"),
		truncFailures: meter.Counter("trunc_failures_total"),

		responses:             meter.Counter("responses_total"),
		downstreamSendErrors:  meter.Counter("downstream_send_errors_total"),
		downstreamTimeouts:    meter.Counter("downstream_timeouts_total"),
		servfailResponses:     meter.Counter("servfail_responses_total"),
		noncompliantResponses: meter.Counter("noncompliant_responses_total"),

		cacheHits:   meter.Counter("cache_hits_total"),
		cacheMisses: meter.Counter("cache_misses_total"),

		cpuSysMsec:      meter.Counter("cpu_sys_msec_total"),
		cpuUserMsec:     meter.Counter("cpu_user_msec_total"),
		realMemoryUsage: meter.Gauge("real_memory_usage_bytes"),

		latency0To1:      meter.Counter("latency_0_1ms_total"),
		latency1To10:     meter.Counter("latency_1_10ms_total"),
		latency10To50:    meter.Counter("latency_10_50ms_total"),
		latency50To100:   meter.Counter("latency_50_100ms_total"),
		latency100To1000: meter.Counter("latency_100_1000ms_total"),
		latencySlow:      meter.Counter("latency_slow_total"),

		latencyAvg100:     meter.Gauge("latency_avg100_us"),
		latencyAvg1000:    meter.Gauge("latency_avg1000_us"),
		latencyAvg10000:   meter.Gauge("latency_avg10000_us"),
		latencyAvg1000000: meter.Gauge("latency_avg1000000_us"),
	}
}

func (m *collectorMetrics) observe(s *statistics) {
	m.queries.ObserveTotal(s.Queries)
	m.rdQueries.ObserveTotal(s.RDQueries)
	m.emptyQueries.ObserveTotal(s.EmptyQueries)
	m.ruleDrop.ObserveTotal(s.RuleDrop)
	m.dynBlocked.ObserveTotal(s.DynBlocked)
	m.noPolicy.ObserveTotal(s.NoPolicy)
	m.noncompliantQueries.ObserveTotal(s.NoncompliantQueries)

	m.aclDrops.ObserveTotal(s.ACLDrops)

	m.selfAnswered.ObserveTotal(s.SelfAnswered)
	m.ruleNXDomain.ObserveTotal(s.RuleNXDomain)
	m.ruleRefused.ObserveTotal(s.RuleRefused)
	m.truncFailures.ObserveTotal(s.TruncFailures)

	m.responses.ObserveTotal(s.Responses)
	m.downstreamSendErrors.ObserveTotal(s.DownstreamSendErrors)
	m.downstreamTimeouts.ObserveTotal(s.DownstreamTimeouts)
	m.servfailResponses.ObserveTotal(s.ServfailResponses)
	m.noncompliantResponses.ObserveTotal(s.NoncompliantResponses)

	m.cacheHits.ObserveTotal(s.CacheHits)
	m.cacheMisses.ObserveTotal(s.CacheMisses)

	m.cpuSysMsec.ObserveTotal(s.CPUSysMsec)
	m.cpuUserMsec.ObserveTotal(s.CPUUserMsec)
	m.realMemoryUsage.Observe(s.RealMemoryUsage)

	m.latency0To1.ObserveTotal(s.Latency0To1)
	m.latency1To10.ObserveTotal(s.Latency1To10)
	m.latency10To50.ObserveTotal(s.Latency10To50)
	m.latency50To100.ObserveTotal(s.Latency50To100)
	m.latency100To1000.ObserveTotal(s.Latency100To1000)
	m.latencySlow.ObserveTotal(s.LatencySlow)

	m.latencyAvg100.Observe(s.LatencyAvg100)
	m.latencyAvg1000.Observe(s.LatencyAvg1000)
	m.latencyAvg10000.Observe(s.LatencyAvg10000)
	m.latencyAvg1000000.Observe(s.LatencyAvg1000000)
}
