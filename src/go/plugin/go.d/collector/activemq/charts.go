// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Keep dotted broker names readable. Chart IDs turn dots into underscores,
// so escape literal underscores and other bytes rewritten by the engine or Agent.
func destinationLabel(name string) string {
	const hex = "0123456789ABCDEF"
	const maxLabel = 799 // RRDLABELS_MAX_VALUE_LENGTH includes the terminating byte.
	var b strings.Builder
	b.Grow(min(len(name), maxLabel))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '.':
			b.WriteByte(c)
		default:
			b.WriteByte(':')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
		if b.Len() > maxLabel {
			// Escaped names cannot contain a double colon.
			return fmt.Sprintf("%s::%x", b.String()[:64], sha256.Sum256([]byte(name)))
		}
	}
	return b.String()
}
