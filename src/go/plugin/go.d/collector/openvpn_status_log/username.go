// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// Chart IDs fold dots into underscores, and the Agent normalizes punctuation
// and all-underscore labels. Escape unsafe bytes and the escape marker itself.
func usernameLabel(name string) string {
	if name == "" {
		return ":empty" // An escaped byte always starts with two uppercase hex digits.
	}
	const hex = "0123456789ABCDEF"
	const maxLabel = 799 // RRDLABELS_MAX_VALUE_LENGTH includes the terminating byte.
	// A V1 chart ID ends in _user_traffic or _user_connection_time.
	// Escape the final underscore if a V2 ID would reuse that namespace.
	escapeAt := -1
	for _, suffix := range []string{"user_traffic", "user_connection_time"} {
		if name == suffix || strings.HasSuffix(name, "_"+suffix) {
			escapeAt = strings.LastIndexByte(name, '_')
			break
		}
	}
	onlyUnderscores := strings.Trim(name, "_") == ""
	var b strings.Builder
	b.Grow(min(len(name), maxLabel))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '@', c == '+', c == '_' && !onlyUnderscores && i != escapeAt:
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
