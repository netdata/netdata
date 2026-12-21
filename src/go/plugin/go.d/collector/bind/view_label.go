// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// viewLabel encodes a view name as a chart label value that stays distinct
// after Agent ingestion. Views are matched by their raw names before this.
// The chart engine replaces dots with underscores and the Agent rewrites
// percent signs in labels. A colon and two hex digits survive both, including
// when escaping a literal colon.
func viewLabel(name string) string {
	const hex = "0123456789ABCDEF"
	// RRDLABELS_MAX_VALUE_LENGTH includes the terminating byte. The Agent
	// also treats values that contain only underscores as empty.
	const maxLabel = 799
	onlyUnderscores := strings.Trim(name, "_") == ""
	var b strings.Builder
	b.Grow(min(len(name), maxLabel))
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_' && !onlyUnderscores:
			b.WriteByte(c)
		default:
			b.WriteByte(':')
			b.WriteByte(hex[c>>4])
			b.WriteByte(hex[c&15])
		}
		if b.Len() > maxLabel {
			// A double colon cannot occur in an escaped name.
			return fmt.Sprintf("%s::%x", b.String()[:64], sha256.Sum256([]byte(name)))
		}
	}
	return b.String()
}
