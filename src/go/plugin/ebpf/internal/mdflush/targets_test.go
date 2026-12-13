// SPDX-License-Identifier: GPL-3.0-or-later

package mdflush

import (
	"strings"
	"testing"
)

func TestResolveTarget(t *testing.T) {
	for _, test := range []struct {
		name    string
		symbols string
		target  string
		legacy  bool
	}{
		{
			name:    "prefer submit over make request",
			symbols: "0 t md_make_request\n0 t md_submit_bio\n",
			target:  "md_submit_bio",
		},
		{
			name:    "loaded MD module",
			symbols: "0 t md_submit_bio\t[md_mod]\n",
			target:  "md_mod:md_submit_bio",
		},
		{
			name:    "older loaded MD module",
			symbols: "0 t md_make_request\t[md_mod]\n",
			target:  "md_mod:md_make_request",
			legacy:  true,
		},
		{
			name:    "driver entry unavailable",
			symbols: "0 t md_handle_request\n0 d md_submit_bio\n0 t md_submit_bio\t[other]\n",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			target, legacy, err := resolveTarget(strings.NewReader(test.symbols))
			if target != test.target || legacy != test.legacy || (err != nil) != (test.target == "") {
				t.Fatalf("resolveTarget returned target %q, legacy %v, error %v", target, legacy, err)
			}
		})
	}
}
