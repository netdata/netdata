// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"github.com/go-ldap/ldap/v3"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	attrMonitorOpInitiated = "monitorOpInitiated"
	attrMonitorOpCompleted = "monitorOpCompleted"
)

var completedOperationFields = map[string]int{
	"cn=Bind,cn=Operations,cn=Monitor":    fieldCompletedBind,
	"cn=Unbind,cn=Operations,cn=Monitor":  fieldCompletedUnbind,
	"cn=Add,cn=Operations,cn=Monitor":     fieldCompletedAdd,
	"cn=Delete,cn=Operations,cn=Monitor":  fieldCompletedDelete,
	"cn=Modify,cn=Operations,cn=Monitor":  fieldCompletedModify,
	"cn=Compare,cn=Operations,cn=Monitor": fieldCompletedCompare,
	"cn=Search,cn=Operations,cn=Monitor":  fieldCompletedSearch,
}

func (c *Collector) collectOperations(entries []*ldap.Entry, values []metrix.SampleValue) {
	// An operation can report either attribute independently, including a real zero.
	var initiated, completed int64
	var haveInitiated, haveCompleted bool
	for _, entry := range entries {
		field, ok := completedOperationFields[entry.DN]
		if !ok {
			continue
		}
		if v, ok := c.readAttribute(entry, attrMonitorOpInitiated); ok {
			initiated += v
			haveInitiated = true
		}
		if v, ok := c.readAttribute(entry, attrMonitorOpCompleted); ok {
			completed += v
			haveCompleted = true
			values[field] = float64(v)
		}
	}
	if haveInitiated {
		values[fieldInitiated] = float64(initiated)
	}
	if haveCompleted {
		values[fieldCompleted] = float64(completed)
	}
}

func newLdapOperationsSearchRequest() *ldap.SearchRequest {
	return ldap.NewSearchRequest(
		"cn=Operations,cn=Monitor",
		ldap.ScopeWholeSubtree,
		ldap.NeverDerefAliases,
		0,
		0,
		false,
		"(objectclass=monitorOperation)",
		[]string{attrMonitorOpInitiated, attrMonitorOpCompleted},
		nil,
	)
}
