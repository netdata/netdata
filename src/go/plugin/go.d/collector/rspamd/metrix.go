// SPDX-License-Identifier: GPL-3.0-or-later

package rspamd

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type collectorMetrics struct {
	ham  metrix.SnapshotCounter
	spam metrix.SnapshotCounter

	reject         metrix.SnapshotCounter
	softReject     metrix.SnapshotCounter
	rewriteSubject metrix.SnapshotCounter
	addHeader      metrix.SnapshotCounter
	greylist       metrix.SnapshotCounter
	noAction       metrix.SnapshotCounter

	scanned            metrix.SnapshotCounter
	learned            metrix.SnapshotCounter
	connections        metrix.SnapshotCounter
	controlConnections metrix.SnapshotCounter
}

func newCollectorMetrics(store metrix.CollectorStore) collectorMetrics {
	meter := store.Write().SnapshotMeter("")
	return collectorMetrics{
		ham:  meter.Counter("ham_total"),
		spam: meter.Counter("spam_total"),

		reject:         meter.Counter("actions_reject_total"),
		softReject:     meter.Counter("actions_soft_reject_total"),
		rewriteSubject: meter.Counter("actions_rewrite_subject_total"),
		addHeader:      meter.Counter("actions_add_header_total"),
		greylist:       meter.Counter("actions_greylist_total"),
		noAction:       meter.Counter("actions_no_action_total"),

		scanned:            meter.Counter("scanned_total"),
		learned:            meter.Counter("learned_total"),
		connections:        meter.Counter("connections_total"),
		controlConnections: meter.Counter("control_connections_total"),
	}
}

func (m *collectorMetrics) observe(s *statResponse) {
	m.ham.ObserveTotal(float64(s.HamCount))
	m.spam.ObserveTotal(float64(s.SpamCount))

	m.reject.ObserveTotal(float64(s.Actions.Reject))
	m.softReject.ObserveTotal(float64(s.Actions.SoftReject))
	m.rewriteSubject.ObserveTotal(float64(s.Actions.RewriteSubject))
	m.addHeader.ObserveTotal(float64(s.Actions.AddHeader))
	m.greylist.ObserveTotal(float64(s.Actions.Greylist))
	m.noAction.ObserveTotal(float64(s.Actions.NoAction))

	m.scanned.ObserveTotal(float64(*s.Scanned))
	m.learned.ObserveTotal(float64(*s.Learned))
	m.connections.ObserveTotal(float64(s.Connections))
	m.controlConnections.ObserveTotal(float64(s.ControlConnections))
}
