// SPDX-License-Identifier: GPL-3.0-or-later

package mysqlfunc

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// periodReadTimeout bounds the read of the period. A response that has its rows does not wait longer for a date.
const periodReadTimeout = 500 * time.Millisecond

// readStatementsStart returns when the first statement of the digest table was counted, or the zero time when the
// server does not tell. The table starts empty when the server starts and after a truncation.
func (f *funcTopQueries) readStatementsStart(ctx context.Context, availableCols map[string]bool) time.Time {
	// A Unix time does not depend on the time zone of the connection.
	const query = `
SELECT UNIX_TIMESTAMP(MIN(FIRST_SEEN))
FROM performance_schema.events_statements_summary_by_digest`

	if !availableCols["FIRST_SEEN"] {
		return time.Time{}
	}
	db, err := f.router.deps.DB()
	if err != nil {
		return time.Time{}
	}
	ctx, cancel := context.WithTimeout(ctx, periodReadTimeout)
	defer cancel()
	var seconds sql.NullFloat64
	if err := db.QueryRowContext(ctx, query).Scan(&seconds); err != nil || seconds.Float64 <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(seconds.Float64), 0).UTC()
}

func topQueriesHelp(start time.Time) string {
	since := ""
	if !start.IsZero() {
		since = fmt.Sprintf(" since %s UTC", start.Format("2006-01-02 15:04"))
	}
	return "The statements that cost the most" + since + ", from performance_schema. The numbers start again when the " +
		"server restarts or the table is truncated. The time picker does not change this period."
}

// topQueriesSortParam returns the sort options of the columns, each with the period that the numbers cover.
func topQueriesSortParam(cols []topQueriesColumn, start time.Time) funcapi.ParamConfig {
	period := "since last reset"
	if !start.IsZero() {
		period = "since " + start.Format(time.DateOnly)
	}
	param := funcapi.BuildSortParam(cols)
	for i := range param.Options {
		param.Options[i].Name += ", " + period
	}
	return param
}
