// SPDX-License-Identifier: GPL-3.0-or-later

// Package ianapen reads IANA's plain-text Private Enterprise Numbers registry.
package ianapen

import (
	"strconv"
	"strings"
)

// Parser pairs a PEN with the organization on the following line.
// Its zero value is ready for use.
type Parser struct {
	number string
}

// ParseLine returns a complete record when it reaches the organization field.
func (p *Parser) ParseLine(line string) (number, organization string, ok bool) {
	// Only the PEN starts in column one. Organizations and contacts can also be numeric.
	if len(line) > 0 && line[0] >= '0' && line[0] <= '9' {
		id := strings.TrimSpace(line)
		if _, err := strconv.ParseUint(id, 10, 64); err == nil {
			p.number = id
			return "", "", false
		}
	}

	number, p.number = p.number, ""
	// Contact fields start four spaces in. Never substitute one for a missing organization.
	if number == "" || strings.HasPrefix(line, "    ") {
		return "", "", false
	}
	organization = strings.TrimSpace(line)
	return number, organization, organization != ""
}
