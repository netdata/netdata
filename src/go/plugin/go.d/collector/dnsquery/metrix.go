// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"math"
	"net"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

const (
	statusSuccess      = "success"
	statusNetworkError = "network_error"
	statusDNSError     = "dns_error"
)

type query struct {
	address    string
	recordType string
	qtype      uint16
	status     metrix.StateSetInstrument
	queryTime  metrix.SnapshotMeasureSetGauge
}

// The set of queries is fixed for the job. Bind the instruments once, after resolving the configured servers.
func (c *Collector) initQueries(types map[string]uint16) []query {
	meter := c.store.Write().SnapshotMeter("").Vec("server", "record_type", "network")
	status := meter.StateSet("query_status",
		metrix.WithStateSetMode(metrix.ModeEnum),
		metrix.WithStateSetStates(statusSuccess, statusNetworkError, statusDNSError),
	)
	timing := meter.MeasureSetGauge("query_time", metrix.WithMeasureSetFields(
		metrix.MeasureFieldSpec{Name: "nanoseconds"},
	))

	queries := make([]query, 0, len(c.Servers)*len(types))
	for _, server := range c.Servers {
		address := net.JoinHostPort(server, strconv.Itoa(c.Port))
		for _, name := range c.RecordTypes {
			queries = append(queries, query{
				address:    address,
				recordType: name,
				qtype:      types[name],
				status:     status.WithLabelValues(server, name, c.Network),
				queryTime:  timing.WithLabelValues(server, name, c.Network),
			})
		}
	}
	return queries
}

func (q query) write(status string, rtt time.Duration) {
	q.status.Enable(status)

	// A transport failure keeps the timing chart alive with a gap, even on the first poll.
	ns := float64(rtt.Nanoseconds())
	if status == statusNetworkError {
		ns = math.NaN()
	}
	q.queryTime.ObservePoint(metrix.MeasureSetPoint{Values: []float64{ns}})
}
