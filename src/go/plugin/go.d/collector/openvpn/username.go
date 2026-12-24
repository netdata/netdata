// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Chart IDs fold dots into underscores, and the Agent normalizes punctuation
// and all-underscore labels. Escape unsafe bytes and the escape marker itself.
func usernameLabel(name string) string {
	const hex = "0123456789ABCDEF"
	const maxLabel = 799 // RRDLABELS_MAX_VALUE_LENGTH includes the terminating byte.
	onlyUnderscores := strings.Trim(name, "_") == ""
	var b strings.Builder
	b.Grow(min(len(name), maxLabel))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '@', c == '+', c == '_' && !onlyUnderscores:
			b.WriteByte(c)
		default:
			b.WriteByte(':')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
		if b.Len() > maxLabel {
			// A double colon cannot occur in an escaped name.
			return fmt.Sprintf("::%x", sha256.Sum256([]byte(name)))
		}
	}
	return b.String()
}
