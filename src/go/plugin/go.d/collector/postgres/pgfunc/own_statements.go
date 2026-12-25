// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import "fmt"

// StatementMarker follows the first word of every SQL statement the collector sends: SELECT /* netdata */ 1.
// pg_stat_statements and pg_stat_monitor keep it there in the text they record, and the query ID of a planned statement
// ignores it, so a recorded text with the marker there is Netdata's own statement, whichever role sent it.
const StatementMarker = "/* netdata */"

// OwnStatementSQL is a SQL condition that is true when StatementMarker follows the first word of the text expression
// textExpr or starts the text. Earlier versions sent the marker first, and a statistics entry keeps the text of its
// first run. The marker is ASCII, so the search holds in every server encoding.
func OwnStatementSQL(textExpr string) string {
	return fmt.Sprintf("pg_catalog.strpos(%[1]s, '%[2]s') OPERATOR(pg_catalog.=) "+
		"ANY (ARRAY[1, pg_catalog.strpos(%[1]s, ' ') OPERATOR(pg_catalog.+) 1])", textExpr, StatementMarker)
}
