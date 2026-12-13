// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import "strconv"

// StatementMarker starts every SQL statement the collector sends. pg_stat_statements and pg_stat_monitor keep it in
// the text they record, and the query ID of a planned statement ignores it, so a recorded text that starts with it is
// Netdata's own statement, whichever role sent it.
const StatementMarker = "/* netdata */"

// OwnStatementSQL is a SQL condition that is true when the text expression textExpr starts with StatementMarker.
// The marker is ASCII, so the comparison holds in every server encoding.
func OwnStatementSQL(textExpr string) string {
	return "pg_catalog.left(" + textExpr + ", " + strconv.Itoa(len(StatementMarker)) + ") = '" + StatementMarker + "'"
}
