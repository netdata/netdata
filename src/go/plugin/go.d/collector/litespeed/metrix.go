// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package litespeed

import (
	"math"
	"slices"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// These positions are shared by the worker totals and the measure set.
var reportFields = [...]string{
	"REQ_PER_SEC", "REQ_PROCESSING",
	"BPS_IN", "BPS_OUT", "SSL_BPS_IN", "SSL_BPS_OUT",
	"AVAILCONN", "PLAINCONN", "AVAILSSL", "SSLCONN",
	"PUB_CACHE_HITS_PER_SEC", "PRIVATE_CACHE_HITS_PER_SEC", "STATIC_HITS_PER_SEC",
}

func newReportGauge(store metrix.CollectorStore) metrix.SnapshotMeasureSetGauge {
	fields := make([]metrix.MeasureFieldSpec, len(reportFields))
	for i, name := range reportFields {
		fields[i].Name = strings.ToLower(name)
	}
	return store.Write().SnapshotMeter("").MeasureSetGauge("report", metrix.WithMeasureSetFields(fields...))
}

type reportTotals [len(reportFields)]float64

func newReportTotals() reportTotals {
	var totals reportTotals
	// A field no worker reported stays on its chart as a gap.
	for i := range totals {
		totals[i] = math.NaN()
	}
	return totals
}

func (totals *reportTotals) add(name string, value float64) bool {
	i := slices.Index(reportFields[:], name)
	if i < 0 {
		return false
	}

	// Truncate each worker's contribution before summing. Rates are in hundredths.
	var n int64
	switch name {
	case "REQ_PER_SEC", "PUB_CACHE_HITS_PER_SEC", "PRIVATE_CACHE_HITS_PER_SEC", "STATIC_HITS_PER_SEC":
		n = int64(value * 100)
	case "BPS_IN", "BPS_OUT", "SSL_BPS_IN", "SSL_BPS_OUT":
		n = int64(value) * 8
	default:
		n = int64(value)
	}
	if math.IsNaN(totals[i]) {
		totals[i] = 0
	}
	totals[i] += float64(n)
	return true
}
