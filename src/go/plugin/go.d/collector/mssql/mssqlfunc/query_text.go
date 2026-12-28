// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/mssql/mssqlfunc/internal/showplan"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/strmutil"
)

const queryTextWarning = "WARNING: Query text may contain unmasked literals (potential PII)."

const (
	maxQueryTextLength = 4096
	// maxParameterListLength is the longest list that is left out. It is enough for 2100 parameters, the most that SQL
	// Server allows, with names and types of usual length.
	maxParameterListLength = 64 * 1024
)

// tableQueryText returns a query text as tables and selectors show it. The parameter list depends on the source of the
// text: Query Store writes its own, a batch has the one of the client, and a running statement has none. Without it a
// query looks the same everywhere.
func tableQueryText(text string) string {
	statement := showplan.WithoutParameters(text)
	// SQL cuts long texts, see queryTextSQL. After a longer list so little of the statement can be left that nothing
	// would show the cut.
	if len(text)-len(statement) > maxParameterListLength {
		statement = text
	}
	return strmutil.TruncateText(statement, maxQueryTextLength)
}

// queryTextSQL returns SQL for as much of a query text as tableQueryText needs. One extra character tells a text that
// fits exactly from one that was cut.
func queryTextSQL(text string) string {
	const length = maxQueryTextLength + 1
	return fmt.Sprintf(
		"LEFT(%[1]s, CASE WHEN %[1]s LIKE N'(%%' THEN %[2]d ELSE %[3]d END)",
		text, length+maxParameterListLength, length,
	)
}
