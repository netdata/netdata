// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"iter"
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

// outsideReferences yields the index of each byte of s that is not inside a
// secret reference. A reference runs from "${" to the next '}', as the secret
// resolver scans it (secretresolver's visitAtomicReferenceSpans, which the
// framework does not import); a "${" without a closing '}' is plain text.
func outsideReferences(s string) iter.Seq[int] {
	return func(yield func(int) bool) {
		for i := 0; i < len(s); i++ {
			if strings.HasPrefix(s[i:], "${") {
				if end := strings.IndexByte(s[i+2:], '}'); end >= 0 {
					i += 2 + end
					continue
				}
			}
			if !yield(i) {
				return
			}
		}
	}
}
