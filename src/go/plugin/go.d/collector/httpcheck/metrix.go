// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

// Check results. Every check has exactly one.
const (
	statusSuccess      = "success"
	statusNoConnection = "no_connection"
	statusTimeout      = "timeout"
	statusRedirect     = "redirect"
	statusBadContent   = "bad_content"
	statusBadStatus    = "bad_status"
	statusBadHeader    = "bad_header"
)

var checkStatuses = []string{
	statusSuccess,
	statusNoConnection,
	statusTimeout,
	statusRedirect,
	statusBadContent,
	statusBadStatus,
	statusBadHeader,
}

type metrics struct {
	responseTime   metrix.SnapshotGauge
	responseLength metrix.SnapshotGauge
	status         metrix.StateSetInstrument
	stateDuration  metrix.SnapshotGauge
}

func newMetrics(store metrix.CollectorStore, url string) metrics {
	meter := store.Write().SnapshotMeter("").WithLabels(metrix.Label{
		Key:   "url",
		Value: url,
	})
	return metrics{
		responseTime:   meter.Gauge("response_time"),
		responseLength: meter.Gauge("response_length"),
		status: meter.StateSet("status",
			metrix.WithStateSetMode(metrix.ModeEnum),
			metrix.WithStateSetStates(checkStatuses...),
		),
		stateDuration: meter.Gauge("in_state"),
	}
}
