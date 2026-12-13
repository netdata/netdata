// SPDX-License-Identifier: GPL-3.0-or-later

package acceptfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/internal/samplefunc"
)

var columns = samplefunc.Columns(
	samplefunc.TextColumn("workload", "Listener workload"),
	samplefunc.TextColumn("cgroup_id", "Listener cgroup ID"),
	samplefunc.TextColumn("netns", "Socket network namespace cookie"),
	samplefunc.TextColumn("listener_id", "Listener socket cookie"),
	samplefunc.TextColumn("family", "Address family"),
	samplefunc.TextColumn("address", "Bound address"),
	samplefunc.IntegerColumn("port", "Bound port"),
	samplefunc.CountColumn("latest_overflows", "Overflows in latest interval"),
	samplefunc.CountColumn("window_overflows", "Overflows in window"),
	samplefunc.TimestampColumn(
		"last_affected", "Last affected sample end",
		funcapi.FieldTransformDatetimeUsec, funcapi.FieldSummaryMax, funcapi.FieldSortAscending,
	),
	samplefunc.RowIDColumn(),
)

type rangeBounds struct {
	port, latest, window, lastAffected float64
}

func (b rangeBounds) columns() map[string]any {
	return samplefunc.RangeColumns(columns, map[string]float64{
		"port": b.port, "latest_overflows": b.latest, "window_overflows": b.window, "last_affected": b.lastAffected,
	})
}
