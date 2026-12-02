// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"errors"
	"strings"
)

// statementCheck says whether a statement text may be explained.
//
// EXPLAIN without ANALYZE plans a data-modifying statement even in a read-only transaction and on a standby, and
// then takes write locks and checks write privileges, so this check is what keeps such statements away from
// EXPLAIN. It reads the text the way the server does with standard_conforming_strings on (the plan session sets
// it): comments, string literals, dollar quotes and quoted identifiers never count as keywords or separators.
type statementCheck struct {
	// text is the statement to explain, without a trailing semicolon.
	text string
	// command is the leading keyword in upper case, or "" when the text does not start with one.
	command string
	// reason is empty when the statement may be explained.
	reason string
	// squashedList is set when pg_stat_statements wrote a constant list as one placeholder (PostgreSQL 18+).
	squashedList bool
}

func (c statementCheck) explainable() bool { return c.reason == "" }

// Reasons a statement is not explained. They are shown to the operator.
const (
	reasonUnreadable   = "Netdata could not read the statement text (an unterminated quote or comment, or a quote right after a number)"
	reasonMultiple     = "the text holds more than one statement"
	reasonModifiesData = "it modifies data"
	reasonLocksRows    = "it locks rows (FOR UPDATE or FOR SHARE)"
	reasonCreatesTable = "it creates a table (SELECT INTO)"
	reasonNotRead      = "only SELECT, VALUES, TABLE and WITH statements are explained"
)

// readCommands are the leading keywords of statements that read without modifying data.
var readCommands = map[string]bool{"SELECT": true, "VALUES": true, "TABLE": true, "WITH": true}

// modifyingKeywords start a data-modifying statement or a data-modifying part of WITH. They are unreserved
// keywords, so a column may be named after one; such statements are rejected too.
var modifyingKeywords = map[string]bool{"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true}

// squashedListComment is how pg_stat_statements 1.12 (PostgreSQL 18) writes a list of constants it squashed into
// one placeholder.
const squashedListComment = "/*, ... */"

func checkStatement(text string) statementCheck {
	tokens, squashed, err := lexStatement(text)
	if err != nil {
		return statementCheck{
			text:   text,
			reason: reasonUnreadable,
		}
	}
	check := statementCheck{
		text:         text,
		squashedList: squashed,
	}

	for i, tok := range tokens {
		if tok.kind != tokenSemicolon {
			continue
		}
		if i != len(tokens)-1 {
			check.command = leadingCommand(tokens)
			check.reason = reasonMultiple
			return check
		}
		check.text = strings.TrimSpace(text[:tok.pos])
		tokens = tokens[:i]
	}

	check.command = leadingCommand(tokens)
	switch {
	case modifyingKeywords[check.command]:
		check.reason = reasonModifiesData
		return check
	case !readCommands[check.command]:
		check.reason = reasonNotRead
		return check
	}

	var prev string
	for _, tok := range tokens {
		if tok.kind != tokenWord {
			prev = ""
			continue
		}
		word := strings.ToUpper(tok.text)
		switch {
		case (word == "UPDATE" || word == "SHARE") && (prev == "FOR" || prev == "KEY"):
			check.reason = reasonLocksRows
			return check
		case modifyingKeywords[word]:
			check.reason = reasonModifiesData
			return check
		case word == "INTO":
			check.reason = reasonCreatesTable
			return check
		}
		prev = word
	}
	return check
}

// leadingCommand returns the first keyword after any opening parentheses, in upper case, or "" when the statement
// does not start with a plain word.
func leadingCommand(tokens []token) string {
	for _, tok := range tokens {
		if tok.kind == tokenPunct && tok.text == "(" {
			continue
		}
		if tok.kind != tokenWord || !isASCIIWord(tok.text) {
			return ""
		}
		return strings.ToUpper(tok.text)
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

type tokenKind int

const (
	tokenWord      tokenKind = iota // keyword or identifier
	tokenQuoted                     // quoted identifier
	tokenString                     // string literal, including dollar-quoted and prefixed forms
	tokenParam                      // positional parameter such as $1
	tokenNumber                     // numeric literal
	tokenSemicolon                  // statement separator
	tokenPunct                      // any other character
)

type token struct {
	kind tokenKind
	text string
	pos  int
}

var (
	errUnterminated = errors.New("unterminated quote or comment")
	// errQuoteAfterNumber: PostgreSQL 12-14 read 1E'...' as the number 1 followed by an escape string, newer
	// versions reject it. Such text is not read at all rather than guessed.
	errQuoteAfterNumber = errors.New("quote right after a number")
)

// lexStatement splits SQL text into tokens, dropping whitespace and comments. It follows the PostgreSQL lexer
// (src/backend/parser/scan.l) where that matters for finding keywords and statement separators: nested block
// comments, "--" comments even inside operators, doubled quotes, E'...' escape strings, string continuation across
// newlines, dollar quotes, and "$" inside identifiers. It also reports whether pg_stat_statements squashed a constant
// list.
func lexStatement(s string) (tokens []token, squashedList bool, err error) {
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case isSpace(c):
			i++
		case c == '-' && i+1 < len(s) && s[i+1] == '-':
			end := strings.IndexByte(s[i:], '\n')
			if end < 0 {
				return tokens, squashedList, nil
			}
			i += end + 1
		case c == '/' && i+1 < len(s) && s[i+1] == '*':
			end, ok := blockCommentEnd(s, i)
			if !ok {
				return nil, false, errUnterminated
			}
			if s[i:end] == squashedListComment {
				squashedList = true
			}
			i = end
		case c == '\'':
			end, ok := quotedEnd(s, i, '\'', false)
			if !ok {
				return nil, false, errUnterminated
			}
			tokens = append(tokens, token{
				kind: tokenString,
				text: s[i:end],
				pos:  i,
			})
			i = end
		case c == '"':
			end, ok := quotedEnd(s, i, '"', false)
			if !ok {
				return nil, false, errUnterminated
			}
			tokens = append(tokens, token{
				kind: tokenQuoted,
				text: s[i:end],
				pos:  i,
			})
			i = end
		case c == '$':
			tok, end, err := lexDollar(s, i)
			if err != nil {
				return nil, false, err
			}
			tokens = append(tokens, tok)
			i = end
		case isIdentStart(c):
			end := i + 1
			for end < len(s) && isIdentCont(s[end]) {
				end++
			}
			// E'...' is an escape string: a backslash escapes the next character, a quote included.
			if end-i == 1 && (c == 'E' || c == 'e') && end < len(s) && s[end] == '\'' {
				strEnd, ok := quotedEnd(s, end, '\'', true)
				if !ok {
					return nil, false, errUnterminated
				}
				tokens = append(tokens, token{
					kind: tokenString,
					text: s[i:strEnd],
					pos:  i,
				})
				i = strEnd
				continue
			}
			tokens = append(tokens, token{
				kind: tokenWord,
				text: s[i:end],
				pos:  i,
			})
			i = end
		case isDigit(c) || (c == '.' && i+1 < len(s) && isDigit(s[i+1])):
			// A number never holds "$": in 1$a$ the "$a$" starts a dollar quote.
			end := i + 1
			for end < len(s) && (isIdentStart(s[end]) || isDigit(s[end]) || s[end] == '.') {
				end++
			}
			if end < len(s) && s[end] == '\'' {
				return nil, false, errQuoteAfterNumber
			}
			tokens = append(tokens, token{
				kind: tokenNumber,
				text: s[i:end],
				pos:  i,
			})
			i = end
		case c == ';':
			tokens = append(tokens, token{
				kind: tokenSemicolon,
				text: ";",
				pos:  i,
			})
			i++
		default:
			tokens = append(tokens, token{
				kind: tokenPunct,
				text: s[i : i+1],
				pos:  i,
			})
			i++
		}
	}
	return tokens, squashedList, nil
}

// blockCommentEnd returns the offset after the block comment starting at i; block comments nest.
func blockCommentEnd(s string, i int) (int, bool) {
	depth := 0
	for j := i; j+1 < len(s); {
		switch {
		case s[j] == '/' && s[j+1] == '*':
			depth++
			j += 2
		case s[j] == '*' && s[j+1] == '/':
			depth--
			j += 2
			if depth == 0 {
				return j, true
			}
		default:
			j++
		}
	}
	return 0, false
}

// quotedEnd returns the offset after the quoted text starting at i. A doubled quote stands for one quote; with
// backslashEscapes a backslash also escapes the next character. A string literal continues, with the same escape
// rules, when its closing quote is followed by whitespace holding a newline and another quote.
func quotedEnd(s string, i int, quote byte, backslashEscapes bool) (int, bool) {
	for j := i + 1; j < len(s); j++ {
		switch {
		case backslashEscapes && s[j] == '\\':
			j++
		case s[j] == quote:
			if j+1 < len(s) && s[j+1] == quote {
				j++
				continue
			}
			if quote == '\'' {
				if next, ok := stringContinuation(s, j+1); ok {
					j = next // the loop increment steps past the reopening quote
					continue
				}
			}
			return j + 1, true
		}
	}
	return 0, false
}

// stringContinuation reports whether s continues a string literal at offset k, and where the reopening quote is.
// It matches the lexer's {whitespace_with_newline}{quote}: spaces and "--" comments, at least one newline, and
// after the first newline any whitespace or comments that end in a newline.
func stringContinuation(s string, k int) (int, bool) {
	sawNewline := false
	for k < len(s) {
		switch c := s[k]; {
		case c == '\n' || c == '\r':
			sawNewline = true
			k++
		case isSpace(c):
			k++
		case c == '-' && k+1 < len(s) && s[k+1] == '-':
			end := strings.IndexAny(s[k:], "\n\r")
			if end < 0 {
				return 0, false
			}
			k += end
		case c == '\'':
			return k, sawNewline
		default:
			return 0, false
		}
	}
	return 0, false
}

// lexDollar reads a token starting with "$": a positional parameter ($1), a dollar-quoted string ($$...$$ or
// $tag$...$tag$), or a lone "$" character.
func lexDollar(s string, i int) (token, int, error) {
	j := i + 1
	if j < len(s) && isDigit(s[j]) {
		for j < len(s) && isDigit(s[j]) {
			j++
		}
		return token{
			kind: tokenParam,
			text: s[i:j],
			pos:  i,
		}, j, nil
	}
	// A dollar-quote tag follows identifier rules but cannot contain "$".
	if j < len(s) && isIdentStart(s[j]) {
		for j < len(s) && (isIdentStart(s[j]) || isDigit(s[j])) {
			j++
		}
	}
	if j >= len(s) || s[j] != '$' {
		return token{
			kind: tokenPunct,
			text: "$",
			pos:  i,
		}, i + 1, nil
	}
	delim := s[i : j+1]
	end := strings.Index(s[j+1:], delim)
	if end < 0 {
		return token{}, 0, errUnterminated
	}
	end += j + 1 + len(delim)
	return token{
		kind: tokenString,
		text: s[i:end],
		pos:  i,
	}, end, nil
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// isIdentStart reports an identifier's first byte; bytes of multibyte characters count as letters, as in the
// PostgreSQL lexer.
func isIdentStart(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_' || c >= 0x80
}

func isIdentCont(c byte) bool { return isIdentStart(c) || isDigit(c) || c == '$' }
