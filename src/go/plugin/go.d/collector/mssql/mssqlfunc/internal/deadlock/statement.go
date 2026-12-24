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
			if text := cutStatement(batch, &frames[i]); text != "" {
				return Statement{
					Text: text,
				}
			}
			break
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
		side.Statement.Text = withoutValues(s.Statement.Text)
		if side.Statement.Text == "" && s.Statement.Text != "" {
			side.Statement.Text = "…" // SQL Server cut the batch inside a comment
		}
		for _, lock := range s.Waited {
			if lock.Kind == "applicationlock" {
				lock.Object = "" // a value of the application
			}
			side.Waited = appendNew(side.Waited, lock)
		}
		sides[side.key()] = side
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
func (s *Side) key() string {
	key := strings.ToLower(variable.ReplaceAllString(s.Statement.Text, "?"))
	if s.Statement.Procedure != "" {
		key = s.Statement.Procedure + ":" + strconv.Itoa(s.Statement.Line)
	}
	var waited []string
	for _, lock := range s.Waited {
		waited = append(waited, lock.String())
	}
	slices.Sort(waited)
	return key + "\x00" + strings.Join(waited, "\x00")
}

var (
	// sqlToken matches what can hold a value, or characters that look like one: strings, comments, quoted names,
	// variables, names and numbers. The end of a cut text ends a string or a comment.
	sqlToken = regexp.MustCompile(`(?s)N?'(?:[^']|'')*(?:'|$)` +
		`|/\*.*?(?:\*/|$)|--[^\n]*` +
		`|\[(?:[^\]]|\]\])*(?:\]|$)|"(?:[^"]|"")*(?:"|$)` +
		`|@[\p{L}\p{N}_@#$]*` +
		`|[\p{L}_#][\p{L}\p{N}_@#$]*` +
		`|0[xX][0-9a-fA-F]*|[0-9]+(?:\.[0-9]*)?(?:[eE][+-]?[0-9]+)?|\.[0-9]+(?:[eE][+-]?[0-9]+)?`)
	valueList  = regexp.MustCompile(`\?(?:\s*,\s*\?)+`)
	whitespace = regexp.MustCompile(`\s+`)
	variable   = regexp.MustCompile(`@[\p{L}\p{N}_@#$]+`)
)

// withoutValues replaces the values of a statement with "?" and removes its comments.
func withoutValues(text string) string {
	text = sqlToken.ReplaceAllStringFunc(text, func(token string) string {
		switch c := token[0]; {
		case c == '\'', strings.HasPrefix(token, "N'"), c == '.', c >= '0' && c <= '9':
			return "?"
		case c == '/', c == '-':
			return " "
		default:
			return token
		}
	})
	text = whitespace.ReplaceAllString(text, " ")
	text = valueList.ReplaceAllString(text, "?")
	return strings.TrimRight(strings.TrimSpace(text), "; ")
}
