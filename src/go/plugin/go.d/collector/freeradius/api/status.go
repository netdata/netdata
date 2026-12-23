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
	if _, err := FreeRADIUSTotalAccessRequests_Lookup(resp); err != nil {
		return nil, errNoStatistics
	}

	return &Status{
		Server: Traffic{
			AccessRequests:        uint32(FreeRADIUSTotalAccessRequests_Get(resp)),
			AccessAccepts:         uint32(FreeRADIUSTotalAccessAccepts_Get(resp)),
			AccessRejects:         uint32(FreeRADIUSTotalAccessRejects_Get(resp)),
			AccessChallenges:      uint32(FreeRADIUSTotalAccessChallenges_Get(resp)),
			AuthResponses:         uint32(FreeRADIUSTotalAuthResponses_Get(resp)),
			AuthDuplicateRequests: uint32(FreeRADIUSTotalAuthDuplicateRequests_Get(resp)),
			AuthMalformedRequests: uint32(FreeRADIUSTotalAuthMalformedRequests_Get(resp)),
			AuthInvalidRequests:   uint32(FreeRADIUSTotalAuthInvalidRequests_Get(resp)),
			AuthDroppedRequests:   uint32(FreeRADIUSTotalAuthDroppedRequests_Get(resp)),
			AuthUnknownTypes:      uint32(FreeRADIUSTotalAuthUnknownTypes_Get(resp)),

			AccountingRequests:    uint32(FreeRADIUSTotalAccountingRequests_Get(resp)),
			AccountingResponses:   uint32(FreeRADIUSTotalAccountingResponses_Get(resp)),
			AcctDuplicateRequests: uint32(FreeRADIUSTotalAcctDuplicateRequests_Get(resp)),
			AcctMalformedRequests: uint32(FreeRADIUSTotalAcctMalformedRequests_Get(resp)),
			AcctInvalidRequests:   uint32(FreeRADIUSTotalAcctInvalidRequests_Get(resp)),
			AcctDroppedRequests:   uint32(FreeRADIUSTotalAcctDroppedRequests_Get(resp)),
			AcctUnknownTypes:      uint32(FreeRADIUSTotalAcctUnknownTypes_Get(resp)),
		},
		Proxy: Traffic{
			AccessRequests:        uint32(FreeRADIUSTotalProxyAccessRequests_Get(resp)),
			AccessAccepts:         uint32(FreeRADIUSTotalProxyAccessAccepts_Get(resp)),
			AccessRejects:         uint32(FreeRADIUSTotalProxyAccessRejects_Get(resp)),
			AccessChallenges:      uint32(FreeRADIUSTotalProxyAccessChallenges_Get(resp)),
			AuthResponses:         uint32(FreeRADIUSTotalProxyAuthResponses_Get(resp)),
			AuthDuplicateRequests: uint32(FreeRADIUSTotalProxyAuthDuplicateRequests_Get(resp)),
			AuthMalformedRequests: uint32(FreeRADIUSTotalProxyAuthMalformedRequests_Get(resp)),
			AuthInvalidRequests:   uint32(FreeRADIUSTotalProxyAuthInvalidRequests_Get(resp)),
			AuthDroppedRequests:   uint32(FreeRADIUSTotalProxyAuthDroppedRequests_Get(resp)),
			AuthUnknownTypes:      uint32(FreeRADIUSTotalProxyAuthUnknownTypes_Get(resp)),

			AccountingRequests:    uint32(FreeRADIUSTotalProxyAccountingRequests_Get(resp)),
			AccountingResponses:   uint32(FreeRADIUSTotalProxyAccountingResponses_Get(resp)),
			AcctDuplicateRequests: uint32(FreeRADIUSTotalProxyAcctDuplicateRequests_Get(resp)),
			AcctMalformedRequests: uint32(FreeRADIUSTotalProxyAcctMalformedRequests_Get(resp)),
			AcctInvalidRequests:   uint32(FreeRADIUSTotalProxyAcctInvalidRequests_Get(resp)),
			AcctDroppedRequests:   uint32(FreeRADIUSTotalProxyAcctDroppedRequests_Get(resp)),
			AcctUnknownTypes:      uint32(FreeRADIUSTotalProxyAcctUnknownTypes_Get(resp)),
		},
	}, nil
}
