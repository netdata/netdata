// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

const (
	statusSuccess      = "success"
	statusNoConnection = "no_connection"
	statusTimeout      = "timeout"
	statusRedirect     = "redirect"
	statusBadContent   = "bad_content"
	statusBadStatus    = "bad_status"
	statusBadHeader    = "bad_header"
)

type collectorMetrics struct {
	responseTime   metrix.SnapshotGauge
	responseLength metrix.SnapshotGauge
	status         metrix.StateSetInstrument
	inState        metrix.SnapshotGauge
}

func newCollectorMetrics(store metrix.CollectorStore, url string) collectorMetrics {
	meter := store.Write().SnapshotMeter("").WithLabels(metrix.Label{
		Key:   "url",
		Value: url,
	})
	return collectorMetrics{
		responseTime:   meter.Gauge("response_time"),
		responseLength: meter.Gauge("response_length"),
		status: meter.StateSet("status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(statusSuccess, statusNoConnection, statusTimeout, statusRedirect,
				statusBadContent, statusBadStatus, statusBadHeader),
		),
		inState: meter.Gauge("in_state"),
	}
}
