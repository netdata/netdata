// SPDX-License-Identifier: GPL-3.0-or-later

package tcpoutcome

import (
	"cmp"
	"net/netip"
	"slices"
	"time"
)

// View is one immutable sample. From starts the retained window. ScanStart
// and Through bracket the successful live map scan. Expires accounts for
// both retention and poll freshness.
type View struct {
	From, ScanStart, Through, Expires        time.Time
	Pending, UnknownOutcomes, OmittedDetails uint64
	Rows                                     []Row
	elapsed                                  func() (time.Duration, error)
}

// SampleAge checks elapsed time on the same clock used by the probes.
// A wall-clock correction must never extend a sample past a rotation.
func (v *View) SampleAge() (time.Duration, bool) {
	if v == nil {
		return 0, false
	}
	age := time.Since(v.Through)
	if v.elapsed != nil {
		var err error
		age, err = v.elapsed()
		if err != nil {
			return 0, false
		}
	}
	return age, age >= 0 && age < v.Expires.Sub(v.Through)
}

// Row groups completions by their original workload and transport endpoint.
// A name is a display hint only. Never join the row to a PID at query time.
type Row struct {
	CgroupID    uint64
	NetNS       uint32
	Workload    string
	Address     netip.Addr
	Port        uint16
	Outcome     string
	Count       uint64
	First, Last time.Time
}

// Merge periods by observed identity. A rename never changes the key.
// Prefer the latest verified label and retain the exact completion span.
type group struct {
	cgroup  uint64
	netNS   uint32
	address netip.Addr
	port    uint16
	outcome string
}

func mergeRows(rows []Row) []Row {
	if len(rows) == 0 {
		return nil
	}
	byKey := make(map[group]int, len(rows))
	result := rows[:0]
	for _, row := range rows {
		key := group{row.CgroupID, row.NetNS, row.Address, row.Port, row.Outcome}
		i, exists := byKey[key]
		if !exists {
			byKey[key] = len(result)
			result = append(result, row)
			continue
		}
		old := &result[i]
		old.Count += row.Count
		if row.First.Before(old.First) {
			old.First = row.First
		}
		if row.Workload != "" && (old.Workload == "" || row.Last.After(old.Last)) {
			old.Workload = row.Workload
		}
		if row.Last.After(old.Last) {
			old.Last = row.Last
		}
	}

	slices.SortFunc(result, func(a, b Row) int {
		if c := b.Last.Compare(a.Last); c != 0 {
			return c
		}
		if c := cmp.Compare(a.CgroupID, b.CgroupID); c != 0 {
			return c
		}
		if c := cmp.Compare(a.NetNS, b.NetNS); c != 0 {
			return c
		}
		if c := a.Address.Compare(b.Address); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Port, b.Port); c != 0 {
			return c
		}
		return cmp.Compare(a.Outcome, b.Outcome)
	})
	return result
}
