// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"crypto/sha256"
	"fmt"
	"strings"
)

// maxLabelValueLength is RRDLABELS_MAX_VALUE_LENGTH of the Agent without the terminating byte.
const maxLabelValueLength = 799

// usernameLabel returns a label value that no other username has, also after it becomes a part of a chart ID.
//
// Chart IDs have an underscore in place of a dot, and the Agent replaces most punctuation in label values. A character
// that would not survive becomes a colon and its two hex digits, so `team.a` is `team:2Ea`.
func usernameLabel(name string) string {
	label := escapeUsername(name)
	if len(label) > maxLabelValueLength {
		// Two colons in a row cannot come from an escaped name.
		return fmt.Sprintf("::%x", sha256.Sum256([]byte(name)))
	}
	return label
}

func escapeUsername(name string) string {
	// The Agent drops a label value that has only underscores.
	onlyUnderscores := strings.Trim(name, "_") == ""
	legacySuffix := legacySuffixUnderscore(name)

	var b strings.Builder
	b.Grow(len(name))
	for i := range len(name) {
		c := name[i]
		if isLabelSafe(c) && (c != '_' || !onlyUnderscores && i != legacySuffix) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, ":%02X", c)
		}
	}
	return b.String()
}

func isLabelSafe(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("-_@+", c) != -1
}

// legacySuffixUnderscore returns the position of the underscore to escape in a name such as `vpn_user_traffic`, or -1.
//
// Before framework V2, chart IDs were the username and then `_user_traffic` or `_user_connection_time`. A chart of today
// whose ID ends like that would continue the stored data of another user.
func legacySuffixUnderscore(name string) int {
	for _, suffix := range []string{"user_traffic", "user_connection_time"} {
		if name == suffix || strings.HasSuffix(name, "_"+suffix) {
			return strings.LastIndexByte(name, '_')
		}
	}
	return -1
}
