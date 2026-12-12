// SPDX-License-Identifier: GPL-3.0-or-later

package failuresfunc

import (
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/collector/socket/internal/samplefunc"
)

var columns = samplefunc.Columns(
	samplefunc.TextColumn("workload", "Initiating workload"),
	samplefunc.TextColumn("cgroup_id", "Initiating cgroup ID"),
	samplefunc.TextColumn("netns", "Socket network namespace ID"),
	samplefunc.TextColumn("family", "Observed address family"),
	samplefunc.TextColumn("destination", "Observed destination IP"),
	samplefunc.IntegerColumn("port", "Observed destination port"),
	samplefunc.TextColumn("outcome", "Connection outcome"),
	samplefunc.CountColumn("count", "Unsuccessful completions in the observation window"),
	samplefunc.TimestampColumn(
		"first_seen", "First completion",
		funcapi.FieldTransformDatetime, funcapi.FieldSummaryMin, funcapi.FieldSortAscending,
	),
	samplefunc.TimestampColumn(
		"last_seen", "Last completion",
		funcapi.FieldTransformDatetime, funcapi.FieldSummaryMax, funcapi.FieldSortDescending,
	),
	samplefunc.RowIDColumn(),
)

type rangeBounds struct {
	port, count, firstSeen, lastSeen float64
}

func (b rangeBounds) columns() map[string]any {
	return samplefunc.RangeColumns(columns, map[string]float64{
		"port": b.port, "count": b.count, "first_seen": b.firstSeen, "last_seen": b.lastSeen,
	})
}
