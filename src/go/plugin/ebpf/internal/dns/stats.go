// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"math/bits"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/latency"
)

const (
	RCodeSuccess = iota
	RCodeNameError
	RCodeServerFailure
	RCodeRefused
	RCodeOther
	RCodeUnknown
	rcodeCount
)

// An undecodable response code is outside the 12-bit DNS wire range.
const unknownResponseCode = 0xffff

// Stats contains cumulative observations for one capture run.
type Stats struct {
	Questions             uint64
	Expirations           uint64
	PendingSkips          uint64
	SocketDrops           uint64
	ReassemblyDiscards    uint64
	Replies               [rcodeCount]uint64
	LatencyBuckets        [latency.BucketCount]uint64
	LatencySumNanoseconds uint64
}

func (s *Stats) recordReply(rcode uint16, elapsedUsec uint64) {
	switch rcode {
	case uint16(dnsmessage.RCodeSuccess):
		s.Replies[RCodeSuccess]++
	case uint16(dnsmessage.RCodeNameError):
		s.Replies[RCodeNameError]++
	case uint16(dnsmessage.RCodeServerFailure):
		s.Replies[RCodeServerFailure]++
	case uint16(dnsmessage.RCodeRefused):
		s.Replies[RCodeRefused]++
	case unknownResponseCode:
		s.Replies[RCodeUnknown]++
	default:
		s.Replies[RCodeOther]++
	}

	// Match the inclusive kernel bounds (2, 4, 8, ... microseconds).
	bucket := bits.Len64((max(elapsedUsec, 1) - 1) >> 1)
	s.LatencyBuckets[min(bucket, latency.BucketCount-1)]++
	s.LatencySumNanoseconds += elapsedUsec * 1_000
}
