// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"github.com/go-ldap/ldap/v3"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const attrMonitorCounter = "monitorCounter"

var counterFields = map[string]int{
	"cn=Current,cn=Connections,cn=Monitor":  fieldCurrentConnections,
	"cn=Total,cn=Connections,cn=Monitor":    fieldTotalConnections,
	"cn=Bytes,cn=Statistics,cn=Monitor":     fieldBytesSent,
	"cn=Referrals,cn=Statistics,cn=Monitor": fieldReferralsSent,
	"cn=Entries,cn=Statistics,cn=Monitor":   fieldEntriesSent,
	"cn=Write,cn=Waiters,cn=Monitor":        fieldWriteWaiters,
	"cn=Read,cn=Waiters,cn=Monitor":         fieldReadWaiters,
}

func (c *Collector) collectMonitorCounters(entries []*ldap.Entry, values []metrix.SampleValue) {
	for _, entry := range entries {
		field, ok := counterFields[entry.DN]
		if !ok {
			continue
		}
		if v, ok := c.readAttribute(entry, attrMonitorCounter); ok {
			values[field] = float64(v)
		}
	}
}

func newLdapMonitorCountersSearchRequest() *ldap.SearchRequest {
	return ldap.NewSearchRequest(
		"cn=Monitor",
		ldap.ScopeWholeSubtree,
		ldap.NeverDerefAliases,
		0,
		0,
		false,
		"(objectclass=monitorCounterObject)",
		[]string{attrMonitorCounter},
		nil,
	)
}
