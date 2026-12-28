// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// newTotalsGauge declares one measure for each of reportFields, in the same order.
func newTotalsGauge(store metrix.CollectorStore) metrix.SnapshotMeasureSetGauge {
	fields := make([]metrix.MeasureFieldSpec, len(reportFields))
	for i, field := range reportFields {
		fields[i].Name = strings.ToLower(field.name)
	}
	return store.Write().SnapshotMeter("").MeasureSetGauge("report", metrix.WithMeasureSetFields(fields...))
}
