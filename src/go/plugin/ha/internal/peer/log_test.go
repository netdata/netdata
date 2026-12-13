// SPDX-License-Identifier: GPL-3.0-or-later

package peer

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSplitLevel(t *testing.T) {
	tests := map[string]struct {
		line      string
		wantLevel string
		wantMsg   string
	}{
		"warning":      {line: "[WARN] memberlist: Refuting a suspect message", wantLevel: "WARN", wantMsg: "Refuting a suspect message"},
		"error":        {line: "[ERR] memberlist: Failed to send", wantLevel: "ERR", wantMsg: "Failed to send"},
		"no level":     {line: "plain text", wantMsg: "plain text"},
		"open bracket": {line: "[WARN no close", wantMsg: "[WARN no close"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			level, msg := splitLevel(tc.line)
			assert.Equal(t, tc.wantLevel, level)
			assert.Equal(t, tc.wantMsg, msg)
		})
	}
}
