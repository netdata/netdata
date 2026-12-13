// SPDX-License-Identifier: GPL-3.0-or-later

package tcpoutcome

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestMergePeriodRows(t *testing.T) {
	at := time.Unix(1000, 0)
	early := Row{CgroupID: 9, NetNS: 33, Workload: "old", Address: netip.MustParseAddr("127.0.0.1"),
		Port: 8080, Outcome: "refused", Count: 3, First: at, Last: at.Add(time.Second)}
	late := early
	late.Workload = "current"
	late.Count = 4
	late.First = at.Add(10 * time.Second)
	late.Last = at.Add(11 * time.Second)
	want := late
	want.First = early.First
	want.Count = 7

	for _, input := range [][]Row{{early, late}, {late, early}} {
		require.Equal(t, []Row{want}, mergeRows(input))
	}
	// A missing name must not fragment a verified numeric identity.
	late.Workload = ""
	want.Workload = early.Workload
	require.Equal(t, []Row{want}, mergeRows([]Row{early, late}))

	group, namespace, mapped, port, outcome := early, early, early, early, early
	group.CgroupID++
	namespace.NetNS++
	mapped.Address = netip.MustParseAddr("::ffff:127.0.0.1")
	port.Port++
	outcome.Outcome = "closed_pending"
	wantRows := []Row{want, outcome, port, mapped, namespace, group}
	for _, input := range [][]Row{
		{late, group, port, namespace, outcome, early, mapped},
		{early, namespace, outcome, mapped, port, group, late},
	} {
		require.Equal(t, wantRows, mergeRows(input))
	}
}

func BenchmarkMergeFullTCPWindow(b *testing.B) {
	const perPeriod = 4096
	seed := make([]Row, 2*perPeriod)
	for i := range seed {
		seed[i] = Row{CgroupID: 1, NetNS: 33, Address: netip.MustParseAddr("127.0.0.1"),
			Port: uint16(i), Outcome: "refused", Count: 1, Last: time.Unix(int64(i%169), 0)}
	}
	buf := make([]Row, len(seed))
	b.ReportAllocs()
	for b.Loop() {
		copy(buf, seed)
		mergeRows(buf)
	}
}

func TestSampleAgeUsesElapsedBootTime(t *testing.T) {
	// The clock moved back after the poll. Wall time still appears fresh
	// even though the original retention period has ended.
	through := time.Now()
	var elapsed time.Duration
	var clockErr error
	v := &View{
		Through: through,
		Expires: through.Add(time.Second),
		elapsed: func() (time.Duration, error) { return elapsed, clockErr },
	}
	elapsed = time.Second - 1
	age, ok := v.SampleAge()
	require.True(t, ok)
	require.Equal(t, elapsed, age)
	elapsed++
	_, ok = v.SampleAge()
	require.False(t, ok)
	elapsed, clockErr = 0, errors.New("boot clock unavailable")
	_, ok = v.SampleAge()
	require.False(t, ok)
}
