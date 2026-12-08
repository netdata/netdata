// SPDX-License-Identifier: GPL-3.0-or-later

package workload

import (
	"errors"
	"testing"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
	"github.com/stretchr/testify/require"
)

func TestCounterBaselineAcrossWorkloadActivations(t *testing.T) {
	sub := &Subscription{runtime: scopedRuntime{counts: newScopedCounts()}}
	counts := sub.runtime.counts
	group := []cgroupRow{{Cgroup: 12, ID: "worker"}}
	mark := native.Event{Kind: native.OOMVictim, CgroupID: 12}
	collect := func(readErr error, want ...uint64) {
		t.Helper()
		var got []uint64
		err := sub.CollectWithBaselines(func() error { return readErr }, func(s Series) {
			got = append(got, s.Total(native.OOMVictim))
		})
		require.ErrorIs(t, err, readErr)
		require.Equal(t, want, got)
	}

	// All members can die before the first sample. Failed reads must not
	// consume the baseline, the pending marks, or the final unchanged sample.
	counts.setCgroups(group)
	counts.receive(mark)
	counts.receive(mark)
	counts.setCgroups(nil)
	collect(errors.New("host read failed"))
	collect(nil, 0)
	collect(errors.New("host read failed"))
	collect(nil, 2)
	collect(errors.New("host read failed"))
	collect(nil, 2)
	collect(nil)

	// The Agent still has the old chart. Its new baseline must precede
	// the next mark even when the scope returns with the same total.
	counts.setCgroups(group)
	counts.receive(mark)
	counts.receive(mark)
	collect(nil, 0)
	collect(nil, 2)
	counts.setCgroups(nil)
	collect(nil, 2)
	collect(nil)
}
