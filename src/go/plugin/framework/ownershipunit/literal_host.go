// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"net/netip"
	"strings"
)

// LiteralHost reports whether a host as written is an IP address or a host
// name: letters, digits, '.', '-' and '_'. Anything else, such as a secret
// reference, names a host only once resolved, which a target identity never
// does: a collector keeps it as written and derives nothing from it.
func LiteralHost(host string) bool {
	if host == "" {
		return false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	for _, r := range host {
		if !isHostNameRune(r) {
			return false
		}
	}
	return true
}

func isHostNameRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune(".-_", r)
}
