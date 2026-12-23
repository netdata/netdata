// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type profileMetrics struct {
	syscallCalls metrix.SnapshotCounterVec
	syscallBytes metrix.SnapshotCounterVec
	smb2Calls    metrix.SnapshotCounterVec
	smb2BytesIn  metrix.SnapshotCounterVec
	smb2BytesOut metrix.SnapshotCounterVec
}

func newProfileMetrics(store metrix.CollectorStore) profileMetrics {
	meter := store.Write().SnapshotMeter("")
	syscall := meter.Vec("syscall")
	smb2 := meter.Vec("smb2call")

	return profileMetrics{
		syscallCalls: syscall.Counter("syscall_calls"),
		syscallBytes: syscall.Counter("syscall_bytes"),
		smb2Calls:    smb2.Counter("smb2_calls"),
		smb2BytesIn:  smb2.Counter("smb2_bytes_in"),
		smb2BytesOut: smb2.Counter("smb2_bytes_out"),
	}
}

func (m *profileMetrics) write(p *profile) {
	observeTotals(m.syscallCalls, p.syscallCalls)
	observeTotals(m.syscallBytes, p.syscallBytes)
	observeTotals(m.smb2Calls, p.smb2Calls)
	observeTotals(m.smb2BytesIn, p.smb2BytesIn)
	observeTotals(m.smb2BytesOut, p.smb2BytesOut)
}

func observeTotals(vec metrix.SnapshotCounterVec, totals callTotals) {
	for call, total := range totals {
		vec.WithLabelValues(call).ObserveTotal(float64(total))
	}
}
