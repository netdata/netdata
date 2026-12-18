// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIndexAnyOutsideReferences(t *testing.T) {
	tests := map[string]struct {
		s     string
		chars string
		want  int
	}{
		"no reference":                  {s: "user@host/db", chars: "@/", want: 4},
		"not found":                     {s: "host", chars: "@/", want: -1},
		"empty":                         {s: "", chars: "@", want: -1},
		"inside a reference":            {s: "u:${file:/run/pw}@host/db", chars: "@/", want: 17},
		"only inside a reference":       {s: "${store:vault:prod:a/b#c}", chars: "/#", want: -1},
		"adjacent references":           {s: "${env:A}${file:/b}/x", chars: "/", want: 18},
		"reference ends at the next }":  {s: "${env:A}}/", chars: "}/", want: 8},
		"unclosed reference is text":    {s: "u:${file:/run/pw@host", chars: "/", want: 9},
		"'$' without '{' is text":       {s: "a$b/c", chars: "$", want: 1},
		"'}' before a reference counts": {s: "}${env:A}", chars: "}", want: 0},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, IndexAnyOutsideReferences(test.s, test.chars))
		})
	}
}
