// SPDX-License-Identifier: GPL-3.0-or-later

package socket

import (
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/tcpoutcome"
)

type outcomeMetrics struct {
	started         metrix.SnapshotCounter
	established     metrix.SnapshotCounter
	refused         metrix.SnapshotCounter
	timedOut        metrix.SnapshotCounter
	unreachable     metrix.SnapshotCounter
	localError      metrix.SnapshotCounter
	closedPending   metrix.SnapshotCounter
	otherError      metrix.SnapshotCounter
	unknownOutcomes metrix.SnapshotCounter
	omittedDetails  metrix.SnapshotCounter
}

func newOutcomeMetrics(meter metrix.SnapshotMeter) outcomeMetrics {
	return outcomeMetrics{
		started:         meter.Counter("tcp_connect_started"),
		established:     meter.Counter("tcp_connect_established"),
		refused:         meter.Counter("tcp_connect_refused"),
		timedOut:        meter.Counter("tcp_connect_timed_out"),
		unreachable:     meter.Counter("tcp_connect_unreachable"),
		localError:      meter.Counter("tcp_connect_local_error"),
		closedPending:   meter.Counter("tcp_connect_closed_pending"),
		otherError:      meter.Counter("tcp_connect_other_error"),
		unknownOutcomes: meter.Counter("tcp_connect_unknown_outcomes"),
		omittedDetails:  meter.Counter("tcp_connect_omitted_details"),
	}
}

func (m outcomeMetrics) observe(s tcpoutcome.Counters) {
	m.started.ObserveTotal(metrix.SampleValue(s.Started))
	m.established.ObserveTotal(metrix.SampleValue(s.Established))
	m.refused.ObserveTotal(metrix.SampleValue(s.Refused))
	m.timedOut.ObserveTotal(metrix.SampleValue(s.TimedOut))
	m.unreachable.ObserveTotal(metrix.SampleValue(s.Unreachable))
	m.localError.ObserveTotal(metrix.SampleValue(s.LocalError))
	m.closedPending.ObserveTotal(metrix.SampleValue(s.ClosedPending))
	m.otherError.ObserveTotal(metrix.SampleValue(s.OtherError))
	m.unknownOutcomes.ObserveTotal(metrix.SampleValue(s.UnknownOutcomes))
	m.omittedDetails.ObserveTotal(metrix.SampleValue(s.OmittedDetails))
}
