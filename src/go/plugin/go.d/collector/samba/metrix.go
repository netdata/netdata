// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package samba

import "github.com/netdata/netdata/go/plugins/pkg/metrix"

type profileMetrics struct {
	syscallCalls callCounter
	syscallBytes callCounter
	smb2Calls    callCounter
	smb2BytesIn  callCounter
	smb2BytesOut callCounter
}

func newProfileMetrics(store metrix.CollectorStore) profileMetrics {
	meter := store.Write().SnapshotMeter("")
	syscall := meter.Vec("syscall")
	smb2 := meter.Vec("smb2call")

	return profileMetrics{
		syscallCalls: newCallCounter(syscall.Counter("syscall_calls")),
		syscallBytes: newCallCounter(syscall.Counter("syscall_bytes")),
		smb2Calls:    newCallCounter(smb2.Counter("smb2_calls")),
		smb2BytesIn:  newCallCounter(smb2.Counter("smb2_bytes_in")),
		smb2BytesOut: newCallCounter(smb2.Counter("smb2_bytes_out")),
	}
}

func (m *profileMetrics) write(p *profile) {
	m.syscallCalls.observe(p.syscallCalls)
	m.syscallBytes.observe(p.syscallBytes)
	m.smb2Calls.observe(p.smb2Calls)
	m.smb2BytesIn.observe(p.smb2BytesIn)
	m.smb2BytesOut.observe(p.smb2BytesOut)
}

// hasCalls reports whether Samba has counted any call since the job started.
func (m *profileMetrics) hasCalls() bool {
	return len(m.syscallCalls.counted) > 0 || len(m.smb2Calls.counted) > 0
}

// callCounter writes one total for each call. Samba reports every call that it supports, used or not, and only zeros
// while profiling is off. To chart only what happens, a call is left out until its total is above zero. After that it
// is always written: a restart of Samba sets the total back to zero.
type callCounter struct {
	vec     metrix.SnapshotCounterVec
	counted map[string]bool
}

func newCallCounter(vec metrix.SnapshotCounterVec) callCounter {
	return callCounter{
		vec:     vec,
		counted: make(map[string]bool),
	}
}

func (c *callCounter) observe(totals callTotals) {
	for call, total := range totals {
		if total > 0 {
			c.counted[call] = true
		}
		if c.counted[call] {
			c.vec.WithLabelValues(call).ObserveTotal(float64(total))
		}
	}
}
