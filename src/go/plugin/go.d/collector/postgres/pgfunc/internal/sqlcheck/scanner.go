// SPDX-License-Identifier: GPL-3.0-or-later

package sqlcheck

import (
	"context"
	"strings"
)

type tokenKind uint8

const (
	tokenEnd tokenKind = iota
	tokenWord
	tokenQuoted
	tokenUnicodeIdent
	tokenString
	tokenNumber
	tokenParam
	tokenPunct
)

type token struct {
	kind tokenKind
	text string
}

func (t token) is(text string) bool {
	switch t.kind {
	case tokenWord:
		return len(t.text) == len(text) && strings.EqualFold(t.text, text) && isASCIIWord(t.text)
	case tokenPunct:
		return t.text == text
	default:
		return false
	}
}

// isName reports whether the token can be a name: a word, a quoted identifier or a Unicode identifier.
func (t token) isName() bool {
	return t.kind == tokenWord || t.kind == tokenQuoted || t.kind == tokenUnicodeIdent
}

func (t token) command() string {
	// PostgreSQL command keywords fit well within this bound. Never copy an arbitrarily large identifier
	// into a refused statement's label.
	if t.kind == tokenWord && len(t.text) <= 32 && isASCIIWord(t.text) {
		return strings.ToUpper(t.text)
	}
	return ""
}

func isASCIIWord(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '_' {
			return false
		}
	}
	return s != ""
}

// statementScanner reads one token at a time, following the PostgreSQL lexer (src/backend/parser/scan.l) where
// quoting, comments or token boundaries affect the classifier.
type statementScanner struct {
	ctx          context.Context
	text         string
	prefix       bool
	pos          int
	nextCheck    int
	cancelled    bool
	unreadable   bool
	squashedList bool
}

const statementScanCheckInterval = 4096

func (s *statementScanner) more(i int) bool {
	if i >= s.nextCheck && !s.cancelled {
		s.cancelled = s.ctx.Err() != nil
		s.nextCheck = i + statementScanCheckInterval
	}
	return !s.cancelled && i < len(s.text)
}

func (s *statementScanner) next() token {
	// String continuation and dollar tags can look ahead and then leave bytes unread.
	if s.nextCheck-s.pos > statementScanCheckInterval {
		s.nextCheck = s.pos
	}
	s.skipTrivia()
	start := s.pos
	if s.unreadable || !s.more(start) {
		return token{}
	}
	text := s.text
	i := start + 1
	kind := tokenPunct
	switch c := text[start]; {
	case c == '\'':
		i, kind = s.quotedEnd(start, '\'', false), tokenString
	case c == '"':
		i, kind = s.quotedEnd(start, '"', false), tokenQuoted
	case c == '$':
		i, kind = s.dollarEnd(start)
	case isIdentStart(c):
		kind = tokenWord
		for s.more(i) && isIdentCont(text[i]) {
			i++
		}
		if i-start == 1 {
			switch {
			case (c == 'E' || c == 'e') && i < len(text) && text[i] == '\'':
				i, kind = s.quotedEnd(i, '\'', true), tokenString
			case (c == 'U' || c == 'u') && i+1 < len(text) && text[i] == '&':
				switch text[i+1] {
				case '"':
					i, kind = s.quotedEnd(i+1, '"', false), tokenUnicodeIdent
				case '\'':
					i, kind = s.quotedEnd(i+1, '\'', false), tokenString
				}
			}
		}
	case isDigit(c) || c == '.' && i < len(text) && isDigit(text[i]):
		i, kind = s.numberEnd(start), tokenNumber
		// Older PostgreSQL lexers can split glued junk into another token. Decline rather than guessing.
		if i < len(text) && (text[i] == '\'' || isIdentStart(text[i]) || isDigit(text[i])) {
			s.unreadable = true
		}
	}
	if s.unreadable || s.cancelled {
		return token{}
	}
	s.pos = i
	if s.prefix && i == len(text) {
		return token{}
	}
	return token{kind: kind, text: text[start:i]}
}

// cutStatementEnd, called after the semicolon that ends a statement, returns the statement before the semicolon and
// the text left after the comments and spaces that follow it.
func (s *statementScanner) cutStatementEnd() (statement, rest string) {
	statement = s.text[:s.pos-1]
	s.skipTrivia()
	return statement, s.text[s.pos:]
}

// squashedListComment is how pg_stat_statements 1.12 (PostgreSQL 18) writes a list of constants it squashed into
// one placeholder.
const squashedListComment = "/*, ... */"

func (s *statementScanner) skipTrivia() {
	for s.more(s.pos) {
		i := s.pos
		switch {
		case isSpace(s.text[i]):
			s.pos++
		case strings.HasPrefix(s.text[i:], "--"):
			s.pos = s.lineCommentEnd(i + 2)
		case strings.HasPrefix(s.text[i:], "/*"):
			end := s.blockCommentEnd(i)
			if s.unreadable || s.cancelled {
				s.pos = len(s.text)
				return
			}
			if s.text[i:end] == squashedListComment {
				s.squashedList = true
			}
			s.pos = end
		default:
			return
		}
	}
}

func (s *statementScanner) lineCommentEnd(i int) int {
	for s.more(i) && s.text[i] != '\n' && s.text[i] != '\r' {
		i++
	}
	return i
}

func (s *statementScanner) blockCommentEnd(i int) int {
	depth := 1
	for j := i + 2; s.more(j) && j+1 < len(s.text); {
		switch {
		case strings.HasPrefix(s.text[j:], "/*"):
			depth++
			j += 2
		case strings.HasPrefix(s.text[j:], "*/"):
			depth--
			j += 2
			if depth == 0 {
				return j
			}
		default:
			j++
		}
	}
	s.unreadable = true
	return 0
}

// quotedEnd handles doubled delimiters and escape strings. Only string literals continue after newlines.
func (s *statementScanner) quotedEnd(i int, quote byte, backslashEscapes bool) int {
	for j := i + 1; s.more(j); j++ {
		switch {
		case backslashEscapes && s.text[j] == '\\':
			j++
		case s.text[j] == quote:
			if j+1 < len(s.text) && s.text[j+1] == quote {
				j++
				continue
			}
			if quote == '\'' {
				if next, ok := s.stringContinuation(j + 1); ok {
					j = next // the loop increment steps past the reopening quote
					continue
				}
			}
			return j + 1
		}
	}
	s.unreadable = true
	return 0
}

// stringContinuation matches the lexer's whitespace with a newline and a reopening single quote.
// Line comments can intervene; block comments cannot.
func (s *statementScanner) stringContinuation(i int) (int, bool) {
	newline := false
	for s.more(i) {
		switch c := s.text[i]; {
		case c == '\n' || c == '\r':
			newline = true
			i++
		case isSpace(c):
			i++
		case strings.HasPrefix(s.text[i:], "--"):
			i = s.lineCommentEnd(i + 2)
		case c == '\'':
			return i, newline
		default:
			return 0, false
		}
	}
	return 0, false
}

func (s *statementScanner) dollarEnd(i int) (int, tokenKind) {
	j := i + 1
	if j < len(s.text) && isDigit(s.text[j]) {
		for s.more(j) && isDigit(s.text[j]) {
			j++
		}
		return j, tokenParam
	}
	if j < len(s.text) && isIdentStart(s.text[j]) {
		for s.more(j) && (isIdentStart(s.text[j]) || isDigit(s.text[j])) {
			j++
		}
	}
	if j >= len(s.text) || s.text[j] != '$' {
		return i + 1, tokenPunct
	}
	delim := s.text[i : j+1]
	matched := 0
	for j++; s.more(j); j++ {
		if s.text[j] == delim[matched] {
			matched++
			if matched == len(delim) {
				return j + 1, tokenString
			}
		} else {
			matched = 0
			// Dollar delimiters contain no inner dollar, so only this byte can start another match.
			if s.text[j] == '$' {
				matched = 1
			}
		}
	}
	s.unreadable = true
	return 0, tokenEnd
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// numberEnd follows scan.l for a radix-prefixed integer or a decimal with optional fraction and exponent.
// Underscores between digits and the radix prefixes were introduced in PostgreSQL 16.
func (s *statementScanner) numberEnd(i int) int {
	text := s.text
	n := len(text)
	j := i
	if text[j] == '0' && j+1 < n {
		switch text[j+1] {
		case 'x', 'X', 'o', 'O', 'b', 'B':
			k := j + 2
			for s.more(k) && (isHexDigit(text[k]) || text[k] == '_') {
				k++
			}
			if k > j+2 {
				return k
			}
		}
	}
	for s.more(j) && (isDigit(text[j]) || text[j] == '_') {
		j++
	}
	if j < n && text[j] == '.' {
		j++
		for s.more(j) && (isDigit(text[j]) || text[j] == '_') {
			j++
		}
	}
	if j < n && (text[j] == 'e' || text[j] == 'E') {
		k := j + 1
		if k < n && (text[k] == '+' || text[k] == '-') {
			k++
		}
		if k < n && isDigit(text[k]) {
			k++
			for s.more(k) && (isDigit(text[k]) || text[k] == '_') {
				k++
			}
			j = k
		}
	}
	return j
}

func isHexDigit(c byte) bool {
	return isDigit(c) || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// Bytes of multibyte characters count as identifier letters, as in the PostgreSQL lexer.
func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }
