// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import "github.com/go-ldap/ldap/v3"

const attrCounter = "monitorCounter"

var counterSearch = newMonitorSearch("cn=Monitor", "monitorCounterObject", attrCounter)

// counterFields maps the DN of a counter entry to the field that shows its value.
var counterFields = map[string]int{
	"cn=Current,cn=Connections,cn=Monitor":  fieldCurrentConnections,
	"cn=Total,cn=Connections,cn=Monitor":    fieldTotalConnections,
	"cn=Bytes,cn=Statistics,cn=Monitor":     fieldBytesSent,
	"cn=Entries,cn=Statistics,cn=Monitor":   fieldEntriesSent,
	"cn=Referrals,cn=Statistics,cn=Monitor": fieldReferralsSent,
	"cn=Read,cn=Waiters,cn=Monitor":         fieldReadWaiters,
	"cn=Write,cn=Waiters,cn=Monitor":        fieldWriteWaiters,
}

func (c *Collector) readCounters(entries []*ldap.Entry, values *monitorValues) {
	for _, entry := range entries {
		field, ok := counterFields[entry.DN]
		if !ok {
			continue
		}
		if v, ok := c.readAttribute(entry, attrCounter); ok {
			values[field] = v
		}
	}
}
