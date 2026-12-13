// SPDX-License-Identifier: GPL-3.0-or-later

package ownership

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateGroupName(t *testing.T) {
	tests := map[string]struct {
		name      string
		wantError bool
	}{
		"letters":               {name: "pollers"},
		"digits and separators": {name: "dc-1_a"},
		"longest":               {name: strings.Repeat("a", MaxGroupNameLen)},
		"empty":                 {name: "", wantError: true},
		"slash":                 {name: "a/b", wantError: true},
		"dot":                   {name: "a.b", wantError: true},
		// Distinct groups must not share a state file on case-insensitive file systems.
		"uppercase":            {name: "Pollers", wantError: true},
		"windows device name":  {name: "con", wantError: true},
		"numbered device name": {name: "lpt1", wantError: true},
		"leading dash":         {name: "-pollers", wantError: true},
		"too long":             {name: strings.Repeat("a", MaxGroupNameLen+1), wantError: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			err := ValidateGroupName(test.name)
			if test.wantError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}
