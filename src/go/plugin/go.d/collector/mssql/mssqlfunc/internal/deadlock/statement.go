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
	var outer *frame
	for i := range frames {
		f := &frames[i]
		switch {
		case f.Procedure == "", f.Procedure == "unknown", strings.HasPrefix(f.Procedure, "mssqlsystemresource."):
			continue
		case f.Procedure != "adhoc":
			return Statement{Procedure: f.Procedure, Line: f.Line, Text: f.text()}
		}
		if text := f.text(); text != "" {
			return Statement{Text: text}
		}
		outer = f
	}

	// Only the outermost client frame has offsets into the captured batch.
	if outer != nil {
		return Statement{Text: cutStatement(withoutFirstLineEnd(batch), outer)}
	}
	return Statement{}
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
		text := strings.TrimSpace(string(utf16.Decode(units[start:])))
		if text == "" {
			return "" // SQL Server adds whitespace after the captured batch
		}
		return text + "…"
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

// Pattern returns an empty pattern if any waiting statement is unidentified.
// Only the patterns view needs the sides.
func (d Deadlock) Pattern(includeSides bool) Pattern {
	keys := make([]string, 0, len(d.Sessions))
	var sides map[string]Side
	if includeSides {
		sides = make(map[string]Side, len(d.Sessions))
	}
	for i := range d.Sessions {
		s := &d.Sessions[i]
		side := Side{Statement: s.Statement}
		var sqlKey string
		if includeSides || s.Statement.Procedure == "" {
			side.Statement.Text, sqlKey = patternSQL(s.Statement.Text)
		}
		if s.Statement.Procedure == "" && sqlKey == "" {
			// A batch prefix may contain only unrelated earlier statements.
			return Pattern{}
		}
		for _, lock := range s.Waited {
			if lock.Kind == "applicationlock" {
				lock.Object = "" // a value of the application
			}
			side.Waited = appendNew(side.Waited, lock)
		}
		key := side.key(sqlKey)
		keys = append(keys, key)
		if includeSides {
			sides[key] = side
		}
	}
	slices.Sort(keys)
	keys = slices.Compact(keys)
	digest := sha256.Sum256([]byte(strings.Join(keys, "\n")))
	pattern := Pattern{ID: hex.EncodeToString(digest[:6])}
	if includeSides {
		for _, key := range keys {
			pattern.Sides = append(pattern.Sides, sides[key])
		}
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

type patternToken struct {
	text, key      string
	space, numeric bool
}

// Normalize both outputs from the same tokens. A local parameter stands for
// a value in the key, but its name is useful in the displayed statement.
func patternSQL(text string) (display, key string) {
	var tokens []patternToken
	var space, hasSign bool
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
		id := token
		numeric := false
		switch c := token[0]; {
		case c == '\'', (c == 'N' || c == 'n') && len(token) > 1 && token[1] == '\'':
			token, id = "?", "?"
		case c >= '0' && c <= '9', (c == '.' || c == '$') && len(token) > 1:
			numeric = true
			token, id = "?", "?"
		case c == '@' && len(token) > 1 && token[1] != '@':
			id = "?"
		case token == "+" || token == "-":
			hasSign = true
		case c != '[' && c != '"':
			id = strings.ToLower(token)
		}
		tokens = append(tokens, patternToken{text: token, key: id, space: space, numeric: numeric})
		space = false
	}

	if hasSign {
		tokens = foldNumericSigns(tokens)
	}
	var shown, identity strings.Builder
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		t.show(&shown)
		identity.WriteString(t.key)
		identity.WriteByte(' ')
		if t.key != "in" {
			continue
		}
		n, literal := valueList(tokens[i+1:])
		if n == 0 {
			continue
		}
		identity.WriteString("( ? ) ")
		if literal {
			patternToken{text: "(?)", space: tokens[i+1].space}.show(&shown)
		} else {
			// Parameter names are useful in the displayed statement.
			for _, item := range tokens[i+1 : i+1+n] {
				item.show(&shown)
			}
		}
		i += n
	}
	return strings.TrimRight(shown.String(), "; "), strings.TrimRight(identity.String(), "; ")
}

// Only fold signs where a value can start. Spacing cannot distinguish
// "a -1" from "a - 1". Track TOP counts because the select list starts
// after the count, whereas a normal closing parenthesis ends an operand.
func foldNumericSigns(tokens []patternToken) []patternToken {
	out := tokens[:0]
	var topCounts []bool
	var prev string
	wantValue := true
	for i := 0; i < len(tokens); i++ {
		t := tokens[i]
		if wantValue && (t.key == "-" || t.key == "+") && i+1 < len(tokens) && tokens[i+1].numeric {
			i++
			tokens[i].space = t.space
			t = tokens[i]
		}
		switch t.key {
		case "(":
			topCounts = append(topCounts, prev == "top")
			wantValue = true
		case ")":
			n := len(topCounts)
			wantValue = n > 0 && topCounts[n-1]
			if n > 0 {
				topCounts = topCounts[:n-1]
			}
		case "?":
			wantValue = prev == "top"
		case "percent":
			wantValue = wantValue && (prev == "?" || prev == ")")
		case "ties":
			wantValue = prev == "with"
		case "output":
			// OUTPUT also works as a column name, including t.output.
			wantValue = !wantValue && prev != "."
		case ",", "=", ">", "<", "+", "-", "*", "/", "%", "&", "|", "^", "~",
			"select", "distinct", "all", "top", "by", "return", "between", "and", "or", "not",
			"case", "when", "then", "else", "where", "having", "on":
			wantValue = true
		default:
			wantValue = false
		}
		out = append(out, t)
		prev = t.key
	}
	return out
}

func (t patternToken) show(b *strings.Builder) {
	if t.space && b.Len() > 0 {
		b.WriteByte(' ')
	}
	b.WriteString(t.text)
}

// Only a complete IN list of values collapses. Commas in functions and
// expressions are significant.
func valueList(tokens []patternToken) (length int, literal bool) {
	if len(tokens) == 0 || tokens[0].key != "(" {
		return 0, false
	}
	literal = true
	for i := 1; i+1 < len(tokens) && tokens[i].key == "?"; i += 2 {
		literal = literal && tokens[i].text == "?"
		switch tokens[i+1].key {
		case ")":
			return i + 2, literal
		case ",":
		default:
			return 0, false
		}
	}
	return 0, false
}

// SQL Server can cut a batch inside a string, identifier or comment.
const (
	sqlNumber = `(?:0[xX][0-9a-fA-F]*|(?:\$[-+]?)?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)`
	sqlString = `[Nn]?'(?:[^']|'')*(?:'|$)`
	sqlValue  = `(?:` + sqlString + "|" + sqlNumber + `)`
)

var sqlToken = regexp.MustCompile(`(?s)^(?:` + sqlValue +
	`|--[^\r\n]*|\s+|\[(?:[^\]]|\]\])*(?:\]|$)|"(?:[^"]|"")*(?:"|$)` +
	`|[\p{L}_#@][\p{L}\p{N}_@#$]*|.)`)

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
