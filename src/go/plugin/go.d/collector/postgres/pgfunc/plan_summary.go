// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/postgres/pgfunc/internal/explain"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const maxPlanSummaryLength = 160

// planSummary describes a plan in one line by the tables and indexes it reads, or by its top node when it reads none.
func planSummary(rows []explain.Row) string {
	summary := strings.Join(explain.AccessPaths(rows), ", ")
	if summary == "" && len(rows) > 0 {
		summary = strings.TrimSpace(rows[0].Node)
	}
	return strmutil.TruncateText(summary, maxPlanSummaryLength)
}

// textPlanSummary is the planSummary of a recorded plan text. A cut text loses its last line first, which may hold a
// part of a node.
func textPlanSummary(text string, cut bool) string {
	if cut {
		return planSummary(explain.ParseCutText(text))
	}
	return planSummary(explain.ParseText(text))
}
