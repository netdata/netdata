// SPDX-License-Identifier: GPL-3.0-or-later

package retransmitfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/internal/samplefunc"
)

var columns = samplefunc.Columns(
	samplefunc.TextColumn("workload", "Connecting workload"),
	samplefunc.TextColumn("cgroup_id", "Connecting cgroup ID"),
	samplefunc.TextColumn("netns", "Socket network namespace cookie"),
	samplefunc.TextColumn("family", "Address family"),
	samplefunc.TextColumn("destination", "Observed peer IP"),
	samplefunc.IntegerColumn("port", "Observed peer port"),
	samplefunc.CountColumn("latest_segments", "Retransmitted segments in latest interval"),
	samplefunc.CountColumn("window_segments", "Retransmitted segments in window"),
	samplefunc.TimestampColumn(
		"last_affected", "Last affected sample end",
		funcapi.FieldTransformDatetimeUsec, funcapi.FieldSummaryMax, funcapi.FieldSortDescending,
	),
	samplefunc.RowIDColumn(),
)

type rangeBounds struct {
	port, latest, window, lastAffected float64
}

func (b rangeBounds) columns() map[string]any {
	return samplefunc.RangeColumns(columns, map[string]float64{
		"port": b.port, "latest_segments": b.latest, "window_segments": b.window, "last_affected": b.lastAffected,
	})
}
