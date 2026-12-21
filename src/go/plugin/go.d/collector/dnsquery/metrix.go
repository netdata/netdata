// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"math"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// The outcomes of one query, the states of query_status.
const (
	statusSuccess      = "success"
	statusNetworkError = "network_error"
	statusDNSError     = "dns_error"
)

var queryStatuses = []string{statusSuccess, statusNetworkError, statusDNSError}

type queryMetrics struct {
	status metrix.SnapshotStateSetVec
	// time is a measure set so that a query without an answer can leave a gap, also on the first poll.
	time metrix.SnapshotMeasureSetGaugeVec
}

func newQueryMetrics(store metrix.CollectorStore) queryMetrics {
	meter := store.Write().SnapshotMeter("").Vec("server", "record_type", "network")
	return queryMetrics{
		status: meter.StateSet("query_status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(queryStatuses...),
		),
		time: meter.MeasureSetGauge("query_time",
			metrix.WithMeasureSetFields(metrix.MeasureFieldSpec{
				Name: "nanoseconds",
			}),
		),
	}
}

// query is one server and record type pair, queried on every collection.
type query struct {
	address    string // server:port
	recordType string
	qtype      uint16
	status     metrix.StateSetInstrument
	time       metrix.SnapshotMeasureSetGauge
}

func (q query) observe(status string, rtt time.Duration) {
	q.status.Enable(status)

	ns := float64(rtt.Nanoseconds())
	if status == statusNetworkError {
		ns = math.NaN()
	}
	q.time.ObservePoint(metrix.MeasureSetPoint{
		Values: []float64{ns},
	})
}
