// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import "github.com/go-ldap/ldap/v3"

const (
	attrOpInitiated = "monitorOpInitiated"
	attrOpCompleted = "monitorOpCompleted"
)

var operationSearch = newMonitorSearch(
	"cn=Operations,cn=Monitor", "monitorOperation", attrOpInitiated, attrOpCompleted,
)

// completedOperationFields maps the DN of an operation entry to the field that shows its completed operations. The
// totals count only the operations listed here.
var completedOperationFields = map[string]int{
	"cn=Bind,cn=Operations,cn=Monitor":    fieldCompletedBindOperations,
	"cn=Unbind,cn=Operations,cn=Monitor":  fieldCompletedUnbindOperations,
	"cn=Search,cn=Operations,cn=Monitor":  fieldCompletedSearchOperations,
	"cn=Add,cn=Operations,cn=Monitor":     fieldCompletedAddOperations,
	"cn=Delete,cn=Operations,cn=Monitor":  fieldCompletedDeleteOperations,
	"cn=Modify,cn=Operations,cn=Monitor":  fieldCompletedModifyOperations,
	"cn=Compare,cn=Operations,cn=Monitor": fieldCompletedCompareOperations,
}

func (c *Collector) readOperations(entries []*ldap.Entry, values *monitorValues) {
	for _, entry := range entries {
		field, ok := completedOperationFields[entry.DN]
		if !ok {
			continue
		}
		if v, ok := c.readAttribute(entry, attrOpInitiated); ok {
			values.add(fieldInitiatedOperations, v)
		}
		if v, ok := c.readAttribute(entry, attrOpCompleted); ok {
			values.add(fieldCompletedOperations, v)
			values[field] = v
		}
	}
}
