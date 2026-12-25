// SPDX-License-Identifier: GPL-3.0-or-later

package openldap

import (
	"math"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Positions of the fields in monitorFields and monitorValues.
const (
	fieldCurrentConnections = iota
	fieldTotalConnections
	fieldBytesSent
	fieldEntriesSent
	fieldReferralsSent
	fieldReadWaiters
	fieldWriteWaiters
	fieldInitiatedOperations
	fieldCompletedOperations
	fieldCompletedBindOperations
	fieldCompletedUnbindOperations
	fieldCompletedSearchOperations
	fieldCompletedAddOperations
	fieldCompletedDeleteOperations
	fieldCompletedModifyOperations
	fieldCompletedCompareOperations
)

var monitorFields = [...]metrix.MeasureFieldSpec{
	fieldCurrentConnections:         {Name: "current_connections"},
	fieldTotalConnections:           {Name: "total_connections"},
	fieldBytesSent:                  {Name: "bytes_sent"},
	fieldEntriesSent:                {Name: "entries_sent"},
	fieldReferralsSent:              {Name: "referrals_sent"},
	fieldReadWaiters:                {Name: "read_waiters"},
	fieldWriteWaiters:               {Name: "write_waiters"},
	fieldInitiatedOperations:        {Name: "initiated_operations"},
	fieldCompletedOperations:        {Name: "completed_operations"},
	fieldCompletedBindOperations:    {Name: "completed_bind_operations"},
	fieldCompletedUnbindOperations:  {Name: "completed_unbind_operations"},
	fieldCompletedSearchOperations:  {Name: "completed_search_operations"},
	fieldCompletedAddOperations:     {Name: "completed_add_operations"},
	fieldCompletedDeleteOperations:  {Name: "completed_delete_operations"},
	fieldCompletedModifyOperations:  {Name: "completed_modify_operations"},
	fieldCompletedCompareOperations: {Name: "completed_compare_operations"},
}

// newMonitorGauges declares the server totals as gauges too: counters cannot represent a missing total. The charts
// apply the incremental algorithm.
func newMonitorGauges(meter metrix.SnapshotMeter) metrix.SnapshotMeasureSetGauge {
	return meter.MeasureSetGauge("monitor", metrix.WithMeasureSetFields(monitorFields[:]...))
}

// monitorValues are the values of one poll. NaN marks a missing one, which the charts show as a gap.
type monitorValues [len(monitorFields)]metrix.SampleValue

func newMonitorValues() *monitorValues {
	var values monitorValues
	for field := range values {
		values[field] = math.NaN()
	}
	return &values
}

func (v *monitorValues) add(field int, value metrix.SampleValue) {
	if math.IsNaN(v[field]) {
		v[field] = 0
	}
	v[field] += value
}

func (v *monitorValues) empty() bool {
	for _, value := range v {
		if !math.IsNaN(value) {
			return false
		}
	}
	return true
}
