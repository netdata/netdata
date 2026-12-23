// SPDX-License-Identifier: GPL-3.0-or-later

package api

import (
	"errors"

	"layeh.com/radius"
)

// Status holds the packet totals since the server started.
type Status struct {
	Server Traffic // Packets exchanged with RADIUS clients.
	Proxy  Traffic // Packets exchanged with home servers, for requests that the server proxies.
}

// Traffic holds packet totals. The fields are named after the FreeRADIUS-Total-* attributes.
type Traffic struct {
	AccessRequests        uint32
	AccessAccepts         uint32
	AccessRejects         uint32
	AccessChallenges      uint32
	AuthResponses         uint32
	AuthDuplicateRequests uint32
	AuthMalformedRequests uint32
	AuthInvalidRequests   uint32
	AuthDroppedRequests   uint32
	AuthUnknownTypes      uint32

	AccountingRequests    uint32
	AccountingResponses   uint32
	AcctDuplicateRequests uint32
	AcctMalformedRequests uint32
	AcctInvalidRequests   uint32
	AcctDroppedRequests   uint32
	AcctUnknownTypes      uint32
}

var errNoStatistics = errors.New("the response to the status request has no FreeRADIUS statistics")

// decodeStatus fails if the response has no statistics. That is what the authentication port returns while the `status`
// virtual server is off.
func decodeStatus(resp *radius.Packet) (*Status, error) {
	attrs := freeRADIUSAttributes(resp)
	if _, err := radius.Integer(attrs.Get(attrTotalAccessRequests)); err != nil {
		return nil, errNoStatistics
	}

	total := func(typ radius.Type) uint32 {
		value, _ := radius.Integer(attrs.Get(typ))
		return value
	}

	return &Status{
		Server: Traffic{
			AccessRequests:        total(attrTotalAccessRequests),
			AccessAccepts:         total(attrTotalAccessAccepts),
			AccessRejects:         total(attrTotalAccessRejects),
			AccessChallenges:      total(attrTotalAccessChallenges),
			AuthResponses:         total(attrTotalAuthResponses),
			AuthDuplicateRequests: total(attrTotalAuthDuplicateRequests),
			AuthMalformedRequests: total(attrTotalAuthMalformedRequests),
			AuthInvalidRequests:   total(attrTotalAuthInvalidRequests),
			AuthDroppedRequests:   total(attrTotalAuthDroppedRequests),
			AuthUnknownTypes:      total(attrTotalAuthUnknownTypes),

			AccountingRequests:    total(attrTotalAccountingRequests),
			AccountingResponses:   total(attrTotalAccountingResponses),
			AcctDuplicateRequests: total(attrTotalAcctDuplicateRequests),
			AcctMalformedRequests: total(attrTotalAcctMalformedRequests),
			AcctInvalidRequests:   total(attrTotalAcctInvalidRequests),
			AcctDroppedRequests:   total(attrTotalAcctDroppedRequests),
			AcctUnknownTypes:      total(attrTotalAcctUnknownTypes),
		},
		Proxy: Traffic{
			AccessRequests:        total(attrTotalProxyAccessRequests),
			AccessAccepts:         total(attrTotalProxyAccessAccepts),
			AccessRejects:         total(attrTotalProxyAccessRejects),
			AccessChallenges:      total(attrTotalProxyAccessChallenges),
			AuthResponses:         total(attrTotalProxyAuthResponses),
			AuthDuplicateRequests: total(attrTotalProxyAuthDuplicateRequests),
			AuthMalformedRequests: total(attrTotalProxyAuthMalformedRequests),
			AuthInvalidRequests:   total(attrTotalProxyAuthInvalidRequests),
			AuthDroppedRequests:   total(attrTotalProxyAuthDroppedRequests),
			AuthUnknownTypes:      total(attrTotalProxyAuthUnknownTypes),

			AccountingRequests:    total(attrTotalProxyAccountingRequests),
			AccountingResponses:   total(attrTotalProxyAccountingResponses),
			AcctDuplicateRequests: total(attrTotalProxyAcctDuplicateRequests),
			AcctMalformedRequests: total(attrTotalProxyAcctMalformedRequests),
			AcctInvalidRequests:   total(attrTotalProxyAcctInvalidRequests),
			AcctDroppedRequests:   total(attrTotalProxyAcctDroppedRequests),
			AcctUnknownTypes:      total(attrTotalProxyAcctUnknownTypes),
		},
	}, nil
}
