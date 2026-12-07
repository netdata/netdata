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

// UnknownResponseCode marks an undecodable response code outside the wire range.
const UnknownResponseCode = 0xffff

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

func (s *Stats) recordReply(rcode uint16, elapsedUsec uint64) int {
	switch rcode {
	case uint16(dnsmessage.RCodeSuccess):
		s.Replies[RCodeSuccess]++
	case uint16(dnsmessage.RCodeNameError):
		s.Replies[RCodeNameError]++
	case uint16(dnsmessage.RCodeServerFailure):
		s.Replies[RCodeServerFailure]++
	case uint16(dnsmessage.RCodeRefused):
		s.Replies[RCodeRefused]++
	case UnknownResponseCode:
		s.Replies[RCodeUnknown]++
	default:
		s.Replies[RCodeOther]++
	}

	// Match the inclusive kernel bounds (2, 4, 8, ... microseconds).
	bucket := min(bits.Len64((max(elapsedUsec, 1)-1)>>1), latency.BucketCount-1)
	s.LatencyBuckets[bucket]++
	s.LatencySumNanoseconds += elapsedUsec * 1_000
	return bucket
}
