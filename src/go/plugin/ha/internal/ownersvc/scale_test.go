// SPDX-License-Identifier: GPL-3.0-or-later

package ownersvc

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/ownership"
	"github.com/stretchr/testify/require"
)

// scaleUnits is the design limit of units per group.
const scaleUnits = 10000

// scaleRequests returns one consumer's renewal of scaleUnits units, split as a consumer splits it: each request
// holds as many items as fit in ownership.MaxRequestBytes. An item of this shape takes about 100 bytes on the wire.
func scaleRequests() []*ownership.Request {
	const perRequest = ownership.MaxRequestBytes / 128
	var reqs []*ownership.Request
	for i := 0; i < scaleUnits; i += perRequest {
		req := &ownership.Request{ConsumerID: 1, ConsumerName: "go.d"}
		for j := i; j < min(i+perRequest, scaleUnits); j++ {
			req.Items = append(req.Items, ownership.Item{Unit: ownership.Unit{
				ID:     fmt.Sprintf("target:%032x", j),
				Group:  "dc1",
				Module: "snmp",
				Job:    fmt.Sprintf("switch-%05d", j),
				NodeID: [16]byte{1, byte(j >> 8), byte(j)},
			}})
		}
		reqs = append(reqs, req)
	}
	return reqs
}

func TestAdmissionAtTheUnitLimitWithoutPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := New(Endpoint{}, nil)
		reg := s.Register("dc1", func() {}) // The runtime never publishes.
		start := time.Now()
		for _, req := range scaleRequests() {
			reply, ok := s.HandleOwnership(req)
			require.True(t, ok)
			for _, status := range reply.Statuses {
				require.Equal(t, ownership.StatusPending, status)
			}
		}
		// In virtual time any wait for a publication would advance the clock.
		require.Zero(t, time.Since(start))
		require.Len(t, reg.Units(time.Now()).Units, scaleUnits)
	})
}

// BenchmarkRenewalAtTheUnitLimit renews scaleUnits units of one consumer that the service already holds: the steady
// state of every renewal interval.
func BenchmarkRenewalAtTheUnitLimit(b *testing.B) {
	s := New(Endpoint{}, nil)
	s.Register("dc1", nil)
	reqs := scaleRequests()
	for _, req := range reqs {
		s.HandleOwnership(req)
	}
	b.ResetTimer()
	for b.Loop() {
		for _, req := range reqs {
			s.HandleOwnership(req)
		}
	}
}

// BenchmarkUnitsAtTheUnitLimit reads the unit list a group runtime decides with, at scaleUnits units.
func BenchmarkUnitsAtTheUnitLimit(b *testing.B) {
	s := New(Endpoint{}, nil)
	reg := s.Register("dc1", nil)
	for _, req := range scaleRequests() {
		s.HandleOwnership(req)
	}
	now := s.now()
	for b.Loop() {
		if u := reg.Units(now); len(u.Units) != scaleUnits {
			b.Fatalf("%d units", len(u.Units))
		}
	}
}

// BenchmarkRefusalOverTheUnitLimit answers one request of new units to a group that holds scaleUnits units with live
// leases. Every item is refused without scanning leases before the first possible expiry.
func BenchmarkRefusalOverTheUnitLimit(b *testing.B) {
	s := New(Endpoint{}, logger.New())
	s.log.Mute()
	// The seed leases are never renewed: a fixed clock keeps them live however long the run lasts.
	start := s.now()
	s.now = func() time.Time { return start }
	s.Register("dc1", nil)
	for _, req := range scaleRequests() {
		s.HandleOwnership(req)
	}
	over := &ownership.Request{ConsumerID: 2, ConsumerName: "go.d"}
	for i := range ownership.MaxRequestBytes / 128 {
		over.Items = append(over.Items, ownership.Item{Unit: ownership.Unit{
			ID:     fmt.Sprintf("over:%032x", i),
			Group:  "dc1",
			Module: "snmp",
			Job:    fmt.Sprintf("switch-over-%05d", i),
		}})
	}
	for b.Loop() {
		reply, _ := s.HandleOwnership(over)
		if reply.Statuses[0] != ownership.StatusInvalidUnit {
			b.Fatalf("answered %v", reply.Statuses[0])
		}
	}
}
