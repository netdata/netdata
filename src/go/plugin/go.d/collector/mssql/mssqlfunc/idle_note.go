// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import "time"

// idleNote explains the query of a session that ran nothing when it was read. SQL Server keeps only the last text of such
// a session, and an earlier statement of its transaction can have taken the locks. The note is not part of the query,
// because filters, groups and links use that value.
func idleNote(idle string, openTransactions int, transactionStart, now time.Time, query string) string {
	note := idle
	if open, ok := elapsed(transactionStart, now); ok {
		note += ", transaction open for " + formatGapDuration(open)
	} else if openTransactions > 0 { // reports of SQL Server do not have the start
		note += ", with an open transaction"
	}
	if query != "" {
		note += ". Query is its last one, which may not be the one that took the locks"
	}
	return note
}
