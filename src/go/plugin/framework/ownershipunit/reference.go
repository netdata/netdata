// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"iter"
	"net/url"
	"strings"
)

// IndexAnyOutsideReferences is strings.IndexAny for configuration text as
// written, which can hold secret references: it returns the index of the
// first byte of s that is one of chars and is not inside a reference, or -1.
// It compares bytes, so chars holds ASCII delimiters. A reference stands for
// one value, so a '/', '?', '#' or '@' inside it, such as in a file path, a
// command line or a store path, separates nothing. A collector that reads a
// URL or DSN as written uses it to find the parts its driver will see.
func IndexAnyOutsideReferences(s, chars string) int {
	for i := range outsideReferences(s) {
		if strings.IndexByte(chars, s[i]) >= 0 {
			return i
		}
	}
	return -1
}

// SplitOutsideReferences is strings.Split around each byte of seps that is
// not inside a secret reference: it yields the text between separators, empty
// pieces included, and s itself when no separator is outside references. Like
// IndexAnyOutsideReferences, it compares bytes, so seps holds ASCII
// separators. A collector that splits a DSN or its options as written uses it
// so that a reference, such as a command line with ';' or '&', stays in one
// piece.
func SplitOutsideReferences(s, seps string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for {
			i := IndexAnyOutsideReferences(s, seps)
			if i < 0 {
				yield(s)
				return
			}
			if !yield(s[:i]) {
				return
			}
			s = s[i+1:]
		}
	}
}

// HasReference reports whether s holds a secret reference: "${", then text
// with a ':', then '}'. The resolver leaves a span without ':' as text, so it
// does not count. A reference's value, and so its length, case and encoding,
// is known only once it resolves, so a collector keeps a value that holds one
// as written: it neither decodes, validates nor normalizes it.
func HasReference(s string) bool {
	for range referenceSpans(s) {
		return true
	}
	return false
}

// ParseQuery is url.ParseQuery, without its error, for a query as written: a
// '&', ';' or '=' inside a secret reference separates nothing, and a key or
// value that holds a reference is kept as written, not unescaped. A query
// without references is read by url.ParseQuery itself. A collector reads the
// query of a ParseURL result with it, not with URL.Query.
func ParseQuery(query string) url.Values {
	if !HasReference(query) {
		values, _ := url.ParseQuery(query)
		return values
	}
	values := url.Values{}
	for pair := range SplitOutsideReferences(query, "&") {
		// As url.ParseQuery does, skip an empty pair, one with ';' and one
		// that does not unescape.
		if pair == "" || IndexAnyOutsideReferences(pair, ";") >= 0 {
			continue
		}
		rawKey, rawValue := pair, ""
		if eq := IndexAnyOutsideReferences(pair, "="); eq >= 0 {
			rawKey, rawValue = pair[:eq], pair[eq+1:]
		}
		key, err := unescapeQueryPart(rawKey)
		if err != nil {
			continue
		}
		value, err := unescapeQueryPart(rawValue)
		if err != nil {
			continue
		}
		values[key] = append(values[key], value)
	}
	return values
}

// unescapeQueryPart is url.QueryUnescape for a part that holds no secret
// reference; a part that holds one is kept as written.
func unescapeQueryPart(part string) (string, error) {
	if HasReference(part) {
		return part, nil
	}
	return url.QueryUnescape(part)
}

// escapeInsideReferences percent-encodes each '%', '?' and '#' inside a
// secret reference, so that url.Parse reads a reference in a URL path as path
// text and gives it back unescaped.
func escapeInsideReferences(s string) string {
	var b strings.Builder
	prev := 0
	for start, end := range referenceSpans(s) {
		b.WriteString(s[prev:start])
		for i := start; i < end; i++ {
			switch c := s[i]; c {
			case '%', '?', '#':
				b.WriteString(url.PathEscape(string(c)))
			default:
				b.WriteByte(c)
			}
		}
		prev = end
	}
	b.WriteString(s[prev:])
	return b.String()
}

// outsideReferences yields the index of each byte of s that is not inside a
// secret reference.
func outsideReferences(s string) iter.Seq[int] {
	return func(yield func(int) bool) {
		i := 0
		for start, end := range referenceSpans(s) {
			for ; i < start; i++ {
				if !yield(i) {
					return
				}
			}
			i = end
		}
		for ; i < len(s); i++ {
			if !yield(i) {
				return
			}
		}
	}
}

// referenceSpans yields the start and end (exclusive) of each secret
// reference in s, as the secret resolver reads them (secretresolver's
// visitAtomicReferenceSpans and parseAtomicReference, which the framework
// does not import). A span runs from "${" to the next '}'; it is a reference
// only when it holds a ':', since the resolver leaves a span without one, such
// as "${a}", as text. A "${" without a closing '}' is plain text, and so is the
// rest of s, since no later "${" can close either.
func referenceSpans(s string) iter.Seq2[int, int] {
	return func(yield func(int, int) bool) {
		for i := 0; ; {
			open := strings.Index(s[i:], "${")
			if open < 0 {
				return
			}
			start := i + open
			closing := strings.IndexByte(s[start+2:], '}')
			if closing < 0 {
				return
			}
			i = start + 2 + closing + 1
			if !strings.Contains(s[start+2:i-1], ":") {
				continue
			}
			if !yield(start, i) {
				return
			}
		}
	}
}
