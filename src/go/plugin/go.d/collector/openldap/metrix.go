// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// The same indices bind the LDAP entries to their fields in the monitor snapshot.
const (
	fieldCurrentConnections = iota
	fieldTotalConnections
	fieldBytesSent
	fieldEntriesSent
	fieldReferralsSent
	fieldReadWaiters
	fieldWriteWaiters
	fieldInitiated
	fieldCompleted
	fieldCompletedBind
	fieldCompletedUnbind
	fieldCompletedSearch
	fieldCompletedAdd
	fieldCompletedDelete
	fieldCompletedModify
	fieldCompletedCompare
)

var monitorFields = [...]metrix.MeasureFieldSpec{
	fieldCurrentConnections: {Name: "current_connections"},
	fieldTotalConnections:   {Name: "total_connections"},
	fieldBytesSent:          {Name: "bytes_sent"},
	fieldEntriesSent:        {Name: "entries_sent"},
	fieldReferralsSent:      {Name: "referrals_sent"},
	fieldReadWaiters:        {Name: "read_waiters"},
	fieldWriteWaiters:       {Name: "write_waiters"},
	fieldInitiated:          {Name: "initiated_operations"},
	fieldCompleted:          {Name: "completed_operations"},
	fieldCompletedBind:      {Name: "completed_bind_operations"},
	fieldCompletedUnbind:    {Name: "completed_unbind_operations"},
	fieldCompletedSearch:    {Name: "completed_search_operations"},
	fieldCompletedAdd:       {Name: "completed_add_operations"},
	fieldCompletedDelete:    {Name: "completed_delete_operations"},
	fieldCompletedModify:    {Name: "completed_modify_operations"},
	fieldCompletedCompare:   {Name: "completed_compare_operations"},
}

func newMonitorMetrics(store metrix.CollectorStore) metrix.SnapshotMeasureSetGauge {
	// Only snapshot measure set gauges support unavailable fields. The charts apply
	// the incremental algorithm to the raw totals.
	return store.Write().SnapshotMeter("").MeasureSetGauge("monitor", metrix.WithMeasureSetFields(monitorFields[:]...))
}
