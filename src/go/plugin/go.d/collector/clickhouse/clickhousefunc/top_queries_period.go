// SPDX-License-Identifier: GPL-3.0-or-later

package clickhousefunc

import (
	"context"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// periodReadTimeout bounds the read of the period. A response that has its rows does not wait longer for a date.
const periodReadTimeout = 500 * time.Millisecond

// oldestLoggedDay returns the first day in system.query_log, such as 2026-12-20, or "" when it cannot be read.
func (f *funcTopQueries) oldestLoggedDay(ctx context.Context, logColumns map[string]bool) string {
	const query = "SELECT min(event_date) AS day FROM system.query_log"

	if !logColumns["event_date"] {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, periodReadTimeout)
	defer cancel()
	var result queryResult
	if err := f.router.deps.QueryJSON(ctx, query, &result); err != nil || len(result.Data) == 0 {
		return ""
	}
	day, _ := result.Data[0]["day"].(string)
	if day == "1970-01-01" { // the log is empty
		return ""
	}
	return day
}

func topQueriesHelp(oldestDay string) string {
	period := "in the whole system.query_log"
	if oldestDay != "" {
		period = "since " + oldestDay + ", the oldest day in system.query_log"
	}
	return "The queries that cost the most " + period + ". The time picker does not change this period."
}

// topQueriesSortParam returns the sort options of the columns, each with the period that the numbers cover.
func topQueriesSortParam(columns []topQueriesColumn, oldestDay string) funcapi.ParamConfig {
	period := "whole query log"
	if oldestDay != "" {
		period = "since " + oldestDay
	}
	param := funcapi.BuildSortParam(columns)
	for i := range param.Options {
		param.Options[i].Name += ", " + period
	}
	return param
}
