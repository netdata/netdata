// SPDX-License-Identifier: GPL-3.0-or-later

package explain

// The byte classes below follow the digit, ident_start and ident_cont classes of PostgreSQL's scan.l. The statement
// checker keeps its own copies: it scans input SQL strictly, while this package reads EXPLAIN output leniently.

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// Bytes of multibyte characters count as identifier letters, as in the PostgreSQL lexer.
func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }
