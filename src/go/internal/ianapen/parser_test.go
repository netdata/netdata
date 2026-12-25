// SPDX-License-Identifier: GPL-3.0-or-later

package ianapen

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParserParseLine(t *testing.T) {
	tests := map[string]struct {
		input string
		want  map[string]string
	}{
		"numeric organization and contact": {
			input: "42\r\n  Sun Microsystems\r\n    123456\r\n      contact&example.org\r\n42031\r\n  42\r\n    Contact",
			want:  map[string]string{"42": "Sun Microsystems", "42031": "42"},
		},
		"missing organization before contact": {
			input: "1\n    Contact\n2\n  \n    Contact\n3\n  Example",
			want:  map[string]string{"3": "Example"},
		},
		"next number replaces incomplete record": {
			input: "1\n2\n  Example\n3",
			want:  map[string]string{"2": "Example"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			var parser Parser
			got := make(map[string]string)
			for line := range strings.SplitSeq(tc.input, "\n") {
				if id, org, ok := parser.ParseLine(line); ok {
					got[id] = org
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
