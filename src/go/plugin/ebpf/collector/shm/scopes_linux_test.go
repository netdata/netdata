// SPDX-License-Identifier: GPL-3.0-or-later

package shm

import (
	"testing"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/shm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/workload"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func TestScopeLossMetrics(t *testing.T) {
	ebpftest.CheckScopeLoss(t, "shm", func(r *ebpftest.ScopeLossReader[native.Snapshot]) collectorapi.CollectorV2 {
		c := New(workload.New())
		c.CollectPIDs = true
		c.openScoped = func() (native.ScopedReader, error) { return r, nil }
		return c
	})
}
