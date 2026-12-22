// SPDX-License-Identifier: GPL-3.0-or-later

package freeradius

import "github.com/netdata/netdata/go/plugins/plugin/go.d/collector/freeradius/api"

func (m *collectorMetrics) observe(s *api.Status) {
	m.direct.accessRequests.ObserveTotal(float64(s.AccessRequests))
	m.direct.accessAccepts.ObserveTotal(float64(s.AccessAccepts))
	m.direct.accessRejects.ObserveTotal(float64(s.AccessRejects))
	m.direct.accessChallenges.ObserveTotal(float64(s.AccessChallenges))
	m.direct.authResponses.ObserveTotal(float64(s.AuthResponses))
	m.direct.authDuplicateRequests.ObserveTotal(float64(s.AuthDuplicateRequests))
	m.direct.authMalformedRequests.ObserveTotal(float64(s.AuthMalformedRequests))
	m.direct.authInvalidRequests.ObserveTotal(float64(s.AuthInvalidRequests))
	m.direct.authDroppedRequests.ObserveTotal(float64(s.AuthDroppedRequests))
	m.direct.authUnknownTypes.ObserveTotal(float64(s.AuthUnknownTypes))

	m.direct.accountingRequests.ObserveTotal(float64(s.AccountingRequests))
	m.direct.accountingResponses.ObserveTotal(float64(s.AccountingResponses))
	m.direct.acctDuplicateRequests.ObserveTotal(float64(s.AcctDuplicateRequests))
	m.direct.acctMalformedRequests.ObserveTotal(float64(s.AcctMalformedRequests))
	m.direct.acctInvalidRequests.ObserveTotal(float64(s.AcctInvalidRequests))
	m.direct.acctDroppedRequests.ObserveTotal(float64(s.AcctDroppedRequests))
	m.direct.acctUnknownTypes.ObserveTotal(float64(s.AcctUnknownTypes))

	m.proxy.accessRequests.ObserveTotal(float64(s.ProxyAccessRequests))
	m.proxy.accessAccepts.ObserveTotal(float64(s.ProxyAccessAccepts))
	m.proxy.accessRejects.ObserveTotal(float64(s.ProxyAccessRejects))
	m.proxy.accessChallenges.ObserveTotal(float64(s.ProxyAccessChallenges))
	m.proxy.authResponses.ObserveTotal(float64(s.ProxyAuthResponses))
	m.proxy.authDuplicateRequests.ObserveTotal(float64(s.ProxyAuthDuplicateRequests))
	m.proxy.authMalformedRequests.ObserveTotal(float64(s.ProxyAuthMalformedRequests))
	m.proxy.authInvalidRequests.ObserveTotal(float64(s.ProxyAuthInvalidRequests))
	m.proxy.authDroppedRequests.ObserveTotal(float64(s.ProxyAuthDroppedRequests))
	m.proxy.authUnknownTypes.ObserveTotal(float64(s.ProxyAuthUnknownTypes))

	m.proxy.accountingRequests.ObserveTotal(float64(s.ProxyAccountingRequests))
	m.proxy.accountingResponses.ObserveTotal(float64(s.ProxyAccountingResponses))
	m.proxy.acctDuplicateRequests.ObserveTotal(float64(s.ProxyAcctDuplicateRequests))
	m.proxy.acctMalformedRequests.ObserveTotal(float64(s.ProxyAcctMalformedRequests))
	m.proxy.acctInvalidRequests.ObserveTotal(float64(s.ProxyAcctInvalidRequests))
	m.proxy.acctDroppedRequests.ObserveTotal(float64(s.ProxyAcctDroppedRequests))
	m.proxy.acctUnknownTypes.ObserveTotal(float64(s.ProxyAcctUnknownTypes))
}
