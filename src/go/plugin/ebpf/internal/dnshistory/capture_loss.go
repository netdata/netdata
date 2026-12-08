// SPDX-License-Identifier: GPL-3.0-or-later

package dnshistory

import (
	"math"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
)

// captureLossHorizon describes terminal times affected by a question that
// may have been missed before its pending lifetime began.
type captureLossHorizon struct {
	AfterUsec  int64 `json:"after_usec"`
	BeforeUsec int64 `json:"before_usec"`
}

func (h *captureLossHorizon) merge(next captureLossHorizon) {
	if next.BeforeUsec <= next.AfterUsec {
		return
	}
	if h.BeforeUsec <= next.AfterUsec {
		*h = next
		return
	}
	h.AfterUsec = min(h.AfterUsec, next.AfterUsec)
	h.BeforeUsec = max(h.BeforeUsec, next.BeforeUsec)
}

func (l *Losses) addCapture(sample checkpoint, previous dns.Stats) captureLossHorizon {
	loss := Losses{
		SocketDrops:        sample.stats.SocketDrops - previous.SocketDrops,
		PendingSkips:       sample.stats.PendingSkips - previous.PendingSkips,
		ReassemblyDiscards: sample.stats.ReassemblyDiscards - previous.ReassemblyDiscards,
	}
	l.add(loss)
	through := sample.at
	if loss.SocketDrops != 0 {
		through = max(through, sample.socketStatsThrough)
	}
	horizon := loss.missedStartHorizon(through)
	if horizon != (captureLossHorizon{}) {
		// Drops sampled after the wall checkpoint can also extend into the next window.
		horizon.AfterUsec = sample.at
	}
	return horizon
}

func (l Losses) missedStartHorizon(at int64) captureLossHorizon {
	// Capture can miss a query on the socket, reject it at pending capacity,
	// or discard its stream fragments before ever admitting it. Include the
	// exact terminal timeout deadline in this half-open interval.
	if l.SocketDrops == 0 && l.PendingSkips == 0 && l.ReassemblyDiscards == 0 {
		return captureLossHorizon{}
	}
	const width = dns.QueryTimeoutUsec + 1
	return captureLossHorizon{AfterUsec: at, BeforeUsec: min(at, math.MaxInt64-width) + width}
}
