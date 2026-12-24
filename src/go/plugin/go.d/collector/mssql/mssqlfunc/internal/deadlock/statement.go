// SPDX-License-Identifier: GPL-3.0-or-later

package deadlock

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Statement is what a session ran when the deadlock happened.
type Statement struct {
	Procedure string // empty for a statement that the client sent
	Line      int    // of the procedure
	Text      string
}

// frame is a level of the call stack, the innermost first.
type frame struct {
	Procedure string `xml:"procname,attr"` // "adhoc" for text from the client, "unknown" when there is no name
	Line      int    `xml:"line,attr"`
	Start     string `xml:"stmtstart,attr"` // offsets in bytes of UTF-16 text
	End       string `xml:"stmtend,attr"`
	Text      string `xml:",chardata"`
}

// offsets returns the first and the last byte of the statement. A missing end is the end of the text.
func (f *frame) offsets() (start, end int, hasEnd bool) {
	start, _ = strconv.Atoi(f.Start)
	end, err := strconv.Atoi(f.End)
	return max(start, 0), end, err == nil && end >= 0
}

// text returns the statement that SQL Server wrote into the frame, or an empty string.
func (f *frame) text() string {
	text := strings.TrimSuffix(withoutFirstLineEnd(f.Text), "    ") // added by SQL Server
	if trimmed := strings.TrimSpace(text); trimmed == "" || trimmed == "unknown" {
		return ""
	}
	start, end, hasEnd := f.offsets()
	if hasEnd && len(utf16.Encode([]rune(text))) <= (end-start)/2 {
		// The end is the offset of the last character. SQL Server leaves that character out.
		text += "…"
	}
	return strings.TrimSpace(text)
}

func newStatement(frames []frame, batch string) Statement {
	for i := range frames {
		f := &frames[i]
		switch {
		case f.Procedure == "", f.Procedure == "unknown", strings.HasPrefix(f.Procedure, "mssqlsystemresource."):
		case f.Procedure != "adhoc":
			return Statement{
				Procedure: f.Procedure,
				Line:      f.Line,
				Text:      f.text(),
			}
		case f.text() != "":
			return Statement{
				Text: f.text(),
			}
		}
	}

	// The outermost text from the client is the batch.
	batch = withoutFirstLineEnd(batch)
	for i := len(frames) - 1; i >= 0; i-- {
		if frames[i].Procedure == "adhoc" {
			// A truncated batch can end before this statement. Its earlier
			// commands belong in Batch, never in Query or the pattern.
			return Statement{Text: cutStatement(batch, &frames[i])}
		}
	}
	return Statement{
		Text: strings.TrimSpace(batch),
	}
}

// withoutFirstLineEnd removes the line end that SQL Server writes before a text.
func withoutFirstLineEnd(text string) string {
	return strings.TrimPrefix(strings.TrimPrefix(text, "\r"), "\n")
}

// cutStatement returns the statement of a frame from its batch.
func cutStatement(batch string, f *frame) string {
	units := utf16.Encode([]rune(batch))
	start, end, hasEnd := f.offsets()
	start /= 2
	if start >= len(units) {
		return "" // SQL Server cut the batch before the statement
	}
	if !hasEnd {
		return strings.TrimSpace(string(utf16.Decode(units[start:])))
	}
	if end/2 < start {
		return ""
	}
	if end/2 >= len(units) {
		return strings.TrimSpace(string(utf16.Decode(units[start:]))) + "…"
	}
	return strings.TrimSpace(string(utf16.Decode(units[start : end/2+1])))
}

// Pattern is what deadlocks have in common when the same statements collide on the same objects.
type Pattern struct {
	ID string
	// Sides has one entry for each statement: several sessions can run the same one.
	Sides []Side
}

// Side is a statement and what it waited for.
type Side struct {
	Statement Statement // without values
	Waited    []Lock
}

func newPattern(sessions []Session) Pattern {
	sides := make(map[string]Side, len(sessions))
	for i := range sessions {
		s := &sessions[i]
		side := Side{
			Statement: s.Statement,
		}
		text, key := patternSQL(s.Statement.Text)
		side.Statement.Text = text
		if side.Statement.Text == "" && s.Statement.Text != "" {
			side.Statement.Text = "…" // SQL Server cut the batch inside a comment
		}
		for _, lock := range s.Waited {
			if lock.Kind == "applicationlock" {
				lock.Object = "" // a value of the application
			}
			side.Waited = appendNew(side.Waited, lock)
		}
		sides[side.key(key)] = side
	}
	var keys []string
	for key := range sides {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	digest := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	pattern := Pattern{
		ID: hex.EncodeToString(digest[:6]),
	}
	for _, key := range keys {
		pattern.Sides = append(pattern.Sides, sides[key])
	}
	return pattern
}

// key ignores what differs between clients that send the same statement.
func (s *Side) key(statement string) string {
	if s.Statement.Procedure != "" {
		statement = s.Statement.Procedure + ":" + strconv.Itoa(s.Statement.Line)
	}
	var waited []string
	for _, lock := range s.Waited {
		waited = append(waited, lock.String())
	}
	slices.Sort(waited)
	return statement + "\x00" + strings.Join(waited, "\x00")
}

// Normalize both outputs from the same tokens. A local parameter stands for
// a value in the key, but its name is useful in the displayed statement.
func patternSQL(text string) (display, key string) {
	var shown, identity strings.Builder
	var space, afterIn bool
	for text != "" {
		if strings.HasPrefix(text, "/*") {
			text = afterBlockComment(text[2:])
			space = true
			continue
		}
		token := sqlToken.FindString(text)
		text = text[len(token):]
		if strings.HasPrefix(token, "--") || strings.TrimSpace(token) == "" {
			space = true
			continue
		}
		if space && shown.Len() != 0 {
			shown.WriteByte(' ')
		}
		space = false

		// Collapse literal lists only in IN predicates. Commas in function
		// arguments, quoted names and other expressions are significant.
		if afterIn && token == "(" {
			if list := literalList.FindString(text); list != "" {
				token = "(?)"
				text = text[len(list):]
			}
		}
		afterIn = strings.EqualFold(token, "IN")
		id := token
		switch c := token[0]; {
		case token == "(?)":
			id = "( ? )" // same tokens as a single value
		case c == '\'', (c == 'N' || c == 'n') && len(token) > 1 && token[1] == '\'',
			c >= '0' && c <= '9', (c == '.' || c == '$') && len(token) > 1:
			token, id = "?", "?"
		case c == '@' && len(token) > 1 && token[1] != '@':
			id = "?"
		case c != '[' && c != '"':
			id = strings.ToLower(token)
		}
		shown.WriteString(token)
		identity.WriteString(id)
		identity.WriteByte(' ')
	}
	return strings.TrimRight(shown.String(), "; "), strings.TrimRight(identity.String(), "; ")
}

// SQL Server can cut a batch inside a string, identifier or comment.
const (
	sqlNumber = `(?:0[xX][0-9a-fA-F]*|(?:\$[-+]?)?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)`
	sqlString = `[Nn]?'(?:[^']|'')*(?:'|$)`
	sqlValue  = `(?:` + sqlString + "|" + sqlNumber + `)`
)

var (
	sqlToken = regexp.MustCompile(`(?s)^(?:` + sqlValue +
		`|--[^\r\n]*|\s+|\[(?:[^\]]|\]\])*(?:\]|$)|"(?:[^"]|"")*(?:"|$)` +
		`|[\p{L}_#@][\p{L}\p{N}_@#$]*|.)`)
	literalList = regexp.MustCompile(`^\s*` + sqlValue + `(?:\s*,\s*` + sqlValue + `)+\s*\)`)
)

// Block comments nest. Quotes inside them have no effect on token boundaries.
func afterBlockComment(text string) string {
	for depth := 1; text != ""; {
		switch {
		case strings.HasPrefix(text, "/*"):
			depth++
			text = text[2:]
		case strings.HasPrefix(text, "*/"):
			depth--
			text = text[2:]
			if depth == 0 {
				return text
			}
		default:
			text = text[1:]
		}
	}
	return ""
}
