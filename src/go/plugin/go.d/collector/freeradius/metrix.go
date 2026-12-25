// SPDX-License-Identifier: GPL-3.0-or-later

package freeradius

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/freeradius/api"
)

type collectorMetrics struct {
	server trafficMetrics
	proxy  trafficMetrics
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	return collectorMetrics{
		server: newTrafficMetrics(store.Write().SnapshotMeter("")),
		proxy:  newTrafficMetrics(store.Write().SnapshotMeter("proxy")),
	}
}

func (m *collectorMetrics) observe(s *api.Status) {
	m.server.observe(s.Server)
	m.proxy.observe(s.Proxy)
}

type trafficMetrics struct {
	accessRequests        metrix.SnapshotCounter
	accessAccepts         metrix.SnapshotCounter
	accessRejects         metrix.SnapshotCounter
	accessChallenges      metrix.SnapshotCounter
	authResponses         metrix.SnapshotCounter
	authDuplicateRequests metrix.SnapshotCounter
	authMalformedRequests metrix.SnapshotCounter
	authInvalidRequests   metrix.SnapshotCounter
	authDroppedRequests   metrix.SnapshotCounter
	authUnknownTypes      metrix.SnapshotCounter

	accountingRequests    metrix.SnapshotCounter
	accountingResponses   metrix.SnapshotCounter
	acctDuplicateRequests metrix.SnapshotCounter
	acctMalformedRequests metrix.SnapshotCounter
	acctInvalidRequests   metrix.SnapshotCounter
	acctDroppedRequests   metrix.SnapshotCounter
	acctUnknownTypes      metrix.SnapshotCounter
}

func newTrafficMetrics(meter metrix.SnapshotMeter) trafficMetrics {
	return trafficMetrics{
		accessRequests:        meter.Counter("access_requests_total"),
		accessAccepts:         meter.Counter("access_accepts_total"),
		accessRejects:         meter.Counter("access_rejects_total"),
		accessChallenges:      meter.Counter("access_challenges_total"),
		authResponses:         meter.Counter("auth_responses_total"),
		authDuplicateRequests: meter.Counter("auth_duplicate_requests_total"),
		authMalformedRequests: meter.Counter("auth_malformed_requests_total"),
		authInvalidRequests:   meter.Counter("auth_invalid_requests_total"),
		authDroppedRequests:   meter.Counter("auth_dropped_requests_total"),
		authUnknownTypes:      meter.Counter("auth_unknown_types_total"),

		accountingRequests:    meter.Counter("accounting_requests_total"),
		accountingResponses:   meter.Counter("accounting_responses_total"),
		acctDuplicateRequests: meter.Counter("acct_duplicate_requests_total"),
		acctMalformedRequests: meter.Counter("acct_malformed_requests_total"),
		acctInvalidRequests:   meter.Counter("acct_invalid_requests_total"),
		acctDroppedRequests:   meter.Counter("acct_dropped_requests_total"),
		acctUnknownTypes:      meter.Counter("acct_unknown_types_total"),
	}
}

func (m *trafficMetrics) observe(t api.Traffic) {
	m.accessRequests.ObserveTotal(float64(t.AccessRequests))
	m.accessAccepts.ObserveTotal(float64(t.AccessAccepts))
	m.accessRejects.ObserveTotal(float64(t.AccessRejects))
	m.accessChallenges.ObserveTotal(float64(t.AccessChallenges))
	m.authResponses.ObserveTotal(float64(t.AuthResponses))
	m.authDuplicateRequests.ObserveTotal(float64(t.AuthDuplicateRequests))
	m.authMalformedRequests.ObserveTotal(float64(t.AuthMalformedRequests))
	m.authInvalidRequests.ObserveTotal(float64(t.AuthInvalidRequests))
	m.authDroppedRequests.ObserveTotal(float64(t.AuthDroppedRequests))
	m.authUnknownTypes.ObserveTotal(float64(t.AuthUnknownTypes))

	m.accountingRequests.ObserveTotal(float64(t.AccountingRequests))
	m.accountingResponses.ObserveTotal(float64(t.AccountingResponses))
	m.acctDuplicateRequests.ObserveTotal(float64(t.AcctDuplicateRequests))
	m.acctMalformedRequests.ObserveTotal(float64(t.AcctMalformedRequests))
	m.acctInvalidRequests.ObserveTotal(float64(t.AcctInvalidRequests))
	m.acctDroppedRequests.ObserveTotal(float64(t.AcctDroppedRequests))
	m.acctUnknownTypes.ObserveTotal(float64(t.AcctUnknownTypes))
}
