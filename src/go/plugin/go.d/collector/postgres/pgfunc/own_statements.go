// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

// StatementMarker follows the first word of every SQL statement the collector sends: SELECT /* netdata */ 1.
// pg_stat_statements and pg_stat_monitor keep it there in the text they record, and the query ID of a planned statement
// ignores it, so a recorded text with the marker there is Netdata's own statement, whichever role sent it.
const StatementMarker = "/* netdata */"

// ownStatementPattern is a PostgreSQL regular expression for StatementMarker after the first word or at the start.
// Earlier versions sent the marker first, and a statistics entry keeps the text of its first run.
const ownStatementPattern = `^([A-Za-z]+ )?/[*] netdata [*]/`

// OwnStatementSQL is a SQL condition that is true when the text expression textExpr is Netdata's own statement.
// pg_stat_monitor can return bytes that are not valid in the encoding of the reading database. A regular expression
// accepts them, while functions that count characters, such as left and strpos, can fail the whole query.
func OwnStatementSQL(textExpr string) string {
	return textExpr + " OPERATOR(pg_catalog.~) '" + ownStatementPattern + "'"
}
