// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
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
	// refusal is refusalNone when the statement may be explained.
	refusal statementRefusal
	// squashedList is set when pg_stat_statements wrote a constant list as one placeholder (PostgreSQL 18+).
	squashedList bool
}

// statementRefusal says why a statement is not explained. Query Plan owns the operator text for each code.
type statementRefusal uint8

const (
	refusalNone         statementRefusal = iota // the statement may be explained
	refusalUnreadable                           // an unterminated quote or comment, or junk after a number
	refusalStructure                            // the query commands could not be identified
	refusalMultiple                             // the text holds more than one statement
	refusalModifiesData                         // INSERT, UPDATE, DELETE or MERGE
	refusalLocksRows                            // FOR UPDATE or FOR SHARE
	refusalCreatesTable                         // SELECT INTO
	refusalNotRead                              // not a SELECT, VALUES, TABLE or WITH statement
)

// squashedListComment is how pg_stat_statements 1.12 (PostgreSQL 18) writes a list of constants it squashed into
// one placeholder.
const squashedListComment = "/*, ... */"

func checkFullStatement(ctx context.Context, text string) (statementCheck, error) {
	return classifyStatement(ctx, text, false)
}

// checkStatementPrefix returns only the leading command and a definitive reason for refusal, if any.
// The last token might continue beyond the prefix. A prefix cannot establish eligibility for planning.
func checkStatementPrefix(ctx context.Context, text string) (command string, refusal statementRefusal, err error) {
	check, err := classifyStatement(ctx, text, true)
	switch check.command {
	case "SELECT", "VALUES", "TABLE", "WITH", "INSERT", "UPDATE", "DELETE", "MERGE":
		return check.command, check.refusal, err
	default:
		return "", check.refusal, err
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
		return statementCheck{text: text, refusal: refusalUnreadable}, nil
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
		if !c.scanner.prefix && c.refusal == refusalNone {
			c.refusal = refusalNotRead
		}
		return
	}

	// Track the opening depth of just the active CTE bodies. A closing parenthesis at that depth
	// leads to the next CTE or the outer command. Ordinary read expressions only need a depth counter.
	var bodies []int
	for c.refusal == refusalNone && c.current.kind != tokenEnd {
		c.openParens()
		switch c.current.command() {
		case "INSERT", "UPDATE", "DELETE", "MERGE":
			c.refusal = refusalModifiesData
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
				c.refusal = refusalNotRead
			}
			return
		}

		for c.refusal == refusalNone {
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
	for c.refusal == refusalNone && c.current.kind != tokenEnd && c.depth >= depth {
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
	if c.refusal == refusalNone && !c.scanner.prefix {
		c.refusal = refusalStructure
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
	if c.refusal != refusalNone {
		c.current = token{}
		return
	}
	previous := c.current
	c.current = c.scanner.next()
	// SELECT INTO is followed by a relation name or a table modifier. INTO is also a valid
	// target label and field name, and XML constructors accept NAME into before a comma or ')'.
	if c.intoTarget && (c.current.kind == tokenWord || c.current.kind == tokenQuoted || c.current.kind == tokenUnicodeIdent) {
		c.refusal = refusalCreatesTable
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
				c.refusal = refusalMultiple
			}
		} else {
			c.text = c.text[:end]
		}
		c.current = token{}
	}

	c.checkRowLock()
}

// checkRowLock recognizes PostgreSQL's four SELECT row-lock strengths as the tokens arrive.
func (c *statementClassifier) checkRowLock() {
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
		c.refusal = refusalLocksRows
	default:
		c.lock = ""
	}
}

func (c *statementClassifier) atForArgumentDepth() bool {
	n := len(c.forArgumentDepths)
	return n > 0 && c.forArgumentDepths[n-1] == c.depth
}
