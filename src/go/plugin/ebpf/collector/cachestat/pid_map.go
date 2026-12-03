// SPDX-License-Identifier: GPL-3.0-or-later

package cachestat

import (
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/cachestat"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidshm"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/pidtracker"
)

func cachestatMapRow(row pidtracker.Row[native.Snapshot], origin native.Snapshot) pidshm.CachestatRow {
	// Apps and cgroups derive their ratios from cumulative v6 counters. Keep
	// the counters relative to the verified process's first BPF snapshot.
	relative := func(c native.Snapshot) pidshm.Counters {
		return pidshm.Counters{
			MarkPageAccessed:   uint32(c.MarkPageAccessed - origin.MarkPageAccessed),
			MarkBufferDirty:    uint32(c.MarkBufferDirty - origin.MarkBufferDirty),
			AddToPageCacheLRU:  uint32(c.AddToPageCacheLru - origin.AddToPageCacheLru),
			AccountPageDirtied: uint32(c.AccountPageDirtied - origin.AccountPageDirtied),
		}
	}
	// Derive interval activity before narrowing the cumulative v6 fields.
	var delta native.Snapshot
	addDeltas(&delta, row.Current, row.Previous, func(current, previous uint64) uint64 { return current - previous })
	ratio, totals := pageCacheActivity(delta)
	return pidshm.CachestatRow{
		PID:      row.PID,
		Start:    row.Start,
		Comm:     row.Comm,
		CT:       row.CT,
		Ratio:    int64(ratio),
		Dirty:    int64(totals.dirty),
		Hit:      int64(totals.hits),
		Miss:     int64(totals.misses),
		Current:  relative(row.Current),
		Previous: relative(row.Previous),
	}
}
