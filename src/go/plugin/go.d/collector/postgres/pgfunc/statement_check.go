// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"strings"
)

// statementCheck says whether a statement text may be explained.
//
// EXPLAIN without ANALYZE plans a data-modifying statement even in a read-only transaction and on a standby, and
// then takes write locks and checks write privileges, so this check is what keeps such statements away from
// EXPLAIN. The plan session uses standard_conforming_strings=on. The scanner follows those quoting rules.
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
	reasonUnreadable   = "Netdata could not read the statement text (an unterminated quote or comment, or junk after a number)"
	reasonStructure    = "Netdata could not identify the query commands"
	reasonMultiple     = "the text holds more than one statement"
	reasonModifiesData = "it modifies data"
	reasonLocksRows    = "it locks rows (FOR UPDATE or FOR SHARE)"
	reasonCreatesTable = "it creates a table (SELECT INTO)"
	reasonNotRead      = "only SELECT, VALUES, TABLE and WITH statements are explained"
)

// squashedListComment is how pg_stat_statements 1.12 (PostgreSQL 18) writes a list of constants it squashed into
// one placeholder.
const squashedListComment = "/*, ... */"

func checkStatementContext(ctx context.Context, text string) (statementCheck, error) {
	return classifyStatement(ctx, text, false)
}

// checkStatementPrefix returns only the leading command and a definitive reason for refusal, if any.
// The last token might continue beyond the prefix. A prefix cannot establish eligibility for planning.
func checkStatementPrefix(ctx context.Context, text string) (command, reason string, err error) {
	check, err := classifyStatement(ctx, text, true)
	switch check.command {
	case "SELECT", "VALUES", "TABLE", "WITH", "INSERT", "UPDATE", "DELETE", "MERGE":
		return check.command, check.reason, err
	default:
		return "", check.reason, err
	}
}

func classifyStatement(ctx context.Context, text string, prefix bool) (statementCheck, error) {
	c := statementClassifier{
		statementCheck: statementCheck{text: text},
		scanner: statementScanner{
			ctx:    ctx,
			text:   text,
			prefix: prefix,
		},
	}
	c.run()
	if err := ctx.Err(); err != nil {
		return statementCheck{}, err
	}
	if c.scanner.unreadable && !prefix {
		return statementCheck{text: text, reason: reasonUnreadable}, nil
	}
	c.squashedList = c.scanner.squashedList
	return c.statementCheck, nil
}

type statementClassifier struct {
	statementCheck
	scanner           statementScanner
	current           token
	depth             int
	lock              string
	forArgumentDepths []int
	afterAS           bool // AS introducing a label, including a label that is itself a keyword
	intoTarget        bool // preceding INTO may introduce a destination relation
}

func (c *statementClassifier) run() {
	c.advance()
	c.openParens()
	c.command = c.current.command()
	if c.current.kind == tokenEnd {
		if !c.scanner.prefix && c.reason == "" {
			c.reason = reasonNotRead
		}
		return
	}

	// Track the opening depth of just the active CTE bodies. A closing parenthesis at that depth
	// leads to the next CTE or the outer command. Ordinary read expressions only need a depth counter.
	var bodies []int
	for c.reason == "" && c.current.kind != tokenEnd {
		c.openParens()
		switch c.current.command() {
		case "INSERT", "UPDATE", "DELETE", "MERGE":
			c.reason = reasonModifiesData
			return
		case "WITH":
			c.advance()
			if !c.cteHeader(true) {
				c.invalidStructure()
				return
			}
			bodies = append(bodies, c.depth)
			continue
		case "SELECT", "VALUES", "TABLE":
			// The contents of read commands are opaque except for nested WITH, locks and INTO.
		default:
			if !c.scanner.prefix || c.current.kind == tokenWord {
				c.reason = reasonNotRead
			}
			return
		}

		for c.reason == "" {
			afterOpening := c.current.is("(")
			c.advance()
			switch {
			case c.current.kind == tokenEnd:
				if len(bodies) > 0 {
					c.invalidStructure()
				}
				return
			case afterOpening && c.current.is("WITH"):
				// SQL subqueries begin after an opening parenthesis.
			case len(bodies) > 0 && c.current.is(")") && c.depth == bodies[len(bodies)-1]-1:
				c.advance()
				if !c.cteTrailer() {
					c.invalidStructure()
					return
				}
				if c.take(",") {
					if !c.cteHeader(false) {
						c.invalidStructure()
						return
					}
				} else {
					bodies = bodies[:len(bodies)-1]
					if c.current.kind == tokenEnd {
						c.invalidStructure()
						return
					}
				}
			default:
				continue
			}
			break
		}
	}
}

// cteHeader consumes the CTE name, optional column list and materialization clause. It leaves the opening
// parenthesis of the body current so the caller can track the body's depth.
func (c *statementClassifier) cteHeader(first bool) bool {
	// RECURSIVE is also a valid name. AS or a column list means the name was consumed.
	nameConsumed := first && c.take("RECURSIVE") && (c.current.is("AS") || c.current.is("("))
	if !nameConsumed && !c.identifier() {
		return false
	}
	if c.take("(") && (!c.columns() || !c.take(")")) {
		return false
	}
	if !c.take("AS") {
		return false
	}
	if c.take("NOT") && !c.current.is("MATERIALIZED") {
		return false
	}
	c.take("MATERIALIZED")
	return c.current.is("(")
}

func (c *statementClassifier) cteTrailer() bool {
	if c.take("SEARCH") {
		if (!c.take("DEPTH") && !c.take("BREADTH")) || !c.take("FIRST") || !c.take("BY") ||
			!c.columns() || !c.take("SET") || !c.identifier() {
			return false
		}
	}
	if c.take("CYCLE") {
		if !c.columns() || !c.take("SET") || !c.identifier() {
			return false
		}
		if c.take("TO") {
			if !c.cycleValue("DEFAULT") || !c.cycleValue("USING") {
				return false
			}
		} else if !c.take("USING") {
			return false
		}
		return c.identifier()
	}
	return true
}

// cycleValue consumes a cycle mark constant through the word that follows it. A typed constant
// can have a parenthesized type modifier, so only consider the delimiter at the CTE's depth.
func (c *statementClassifier) cycleValue(delimiter string) bool {
	depth := c.depth
	if c.current.is("(") {
		depth--
	}
	if c.current.kind == tokenEnd || c.current.is(delimiter) {
		return false
	}
	afterDot := false
	for c.reason == "" && c.current.kind != tokenEnd && c.depth >= depth {
		if !afterDot && c.depth == depth && c.take(delimiter) {
			return true
		}
		afterDot = c.current.is(".")
		afterOpening := c.current.is("(")
		c.advance()
		if afterOpening && c.current.is("WITH") {
			return false
		}
	}
	return false
}

func (c *statementClassifier) columns() bool {
	for {
		if !c.identifier() {
			return false
		}
		if !c.take(",") {
			return true
		}
	}
}

func (c *statementClassifier) identifier() bool {
	switch c.current.kind {
	case tokenWord, tokenQuoted:
		c.advance()
		return true
	case tokenUnicodeIdent:
		c.advance()
		if c.take("UESCAPE") {
			if c.current.kind != tokenString {
				return false
			}
			c.advance()
		}
		return true
	default:
		return false
	}
}

func (c *statementClassifier) invalidStructure() {
	if c.reason == "" && !c.scanner.prefix {
		c.reason = reasonStructure
	}
}

func (c *statementClassifier) take(text string) bool {
	if !c.current.is(text) {
		return false
	}
	c.advance()
	return true
}

func (c *statementClassifier) openParens() {
	for c.current.is("(") {
		c.advance()
	}
}

func (c *statementClassifier) advance() {
	if c.reason != "" {
		c.current = token{}
		return
	}
	previous := c.current
	c.current = c.scanner.next()
	// SELECT INTO is followed by a relation name or a table modifier. INTO is also a valid
	// target label and field name, and XML constructors accept NAME into before a comma or ')'.
	if c.intoTarget && (c.current.kind == tokenWord || c.current.kind == tokenQuoted || c.current.kind == tokenUnicodeIdent) {
		c.reason = reasonCreatesTable
		return
	}
	isName := c.afterAS || previous.is(".")
	c.afterAS = c.current.is("AS") && !isName
	c.intoTarget = c.current.is("INTO") && !isName
	switch {
	case c.current.is("("):
		c.depth++
		// SUBSTRING and OVERLAY accept FOR length at the depth of their argument list.
		// A nested subquery can still have a row-locking clause at its own depth.
		if previous.is("SUBSTRING") || previous.is("OVERLAY") {
			c.forArgumentDepths = append(c.forArgumentDepths, c.depth)
		}
	case c.current.is(")"):
		if c.atForArgumentDepth() {
			c.forArgumentDepths = c.forArgumentDepths[:len(c.forArgumentDepths)-1]
		}
		c.depth--
	case c.current.is(";"):
		end := c.scanner.pos - 1
		c.scanner.skipTrivia()
		if c.scanner.pos < len(c.scanner.text) {
			// A lone dash or slash at the cutoff could start a trailing comment.
			rest := c.scanner.text[c.scanner.pos:]
			if !c.scanner.prefix || rest != "-" && rest != "/" {
				c.reason = reasonMultiple
			}
		} else {
			c.text = c.text[:end]
		}
		c.current = token{}
	}

	// Match the four row-lock strengths described in SELECT's FOR clause.
	switch {
	case c.current.is("FOR") && !c.atForArgumentDepth():
		c.lock = "FOR"
	case c.lock == "FOR" && c.current.is("NO"):
		c.lock = "FOR NO"
	case c.lock == "FOR" && c.current.is("KEY"):
		c.lock = "FOR KEY"
	case c.lock == "FOR NO" && c.current.is("KEY"):
		c.lock = "FOR NO KEY"
	case c.lock == "FOR" && (c.current.is("UPDATE") || c.current.is("SHARE")),
		c.lock == "FOR KEY" && c.current.is("SHARE"), c.lock == "FOR NO KEY" && c.current.is("UPDATE"):
		c.reason = reasonLocksRows
	default:
		c.lock = ""
	}
}

func (c *statementClassifier) atForArgumentDepth() bool {
	n := len(c.forArgumentDepths)
	return n > 0 && c.forArgumentDepths[n-1] == c.depth
}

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
