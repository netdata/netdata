// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIndexAnyOutsideReferences(t *testing.T) {
	tests := map[string]struct {
		s     string
		chars string
		want  int
	}{
		"no reference":                 {s: "user@host/db", chars: "@/", want: 4},
		"not found":                    {s: "host", chars: "@/", want: -1},
		"empty":                        {s: "", chars: "@", want: -1},
		"inside a reference":           {s: "u:${file:/run/pw}@host/db", chars: "@/", want: 17},
		"only inside a reference":      {s: "${store:vault:prod:a/b#c}", chars: "/#", want: -1},
		"adjacent references":          {s: "${env:A}${file:/b}/x", chars: "/", want: 18},
		"reference ends at the next }": {s: "${env:A}}/", chars: "}/", want: 8},
		"unclosed reference is text":   {s: "u:${file:/run/pw@host", chars: "/", want: 9},
		// The resolver leaves a span without ':' as text, and scans on after it.
		"span without ':' is text":           {s: "a${b&c}", chars: "&", want: 4},
		"span without ':', then a reference": {s: "${a}${env:B&}&", chars: "&", want: 13},
		"'$' without '{' is text":            {s: "a$b/c", chars: "$", want: 1},
		"'}' before a reference counts":      {s: "}${env:A}", chars: "}", want: 0},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, IndexAnyOutsideReferences(test.s, test.chars))
		})
	}
}

func TestSplitOutsideReferences(t *testing.T) {
	tests := map[string]struct {
		s    string
		seps string
		want []string
	}{
		"no reference":               {s: "a=1&b=2", seps: "&", want: []string{"a=1", "b=2"}},
		"empty":                      {s: "", seps: "&", want: []string{""}},
		"no separator":               {s: "a=1", seps: "&", want: []string{"a=1"}},
		"empty pieces kept":          {s: "&a&&", seps: "&", want: []string{"", "a", "", ""}},
		"any of several separators":  {s: "a;b&c", seps: ";&", want: []string{"a", "b", "c"}},
		"separator inside reference": {s: "p=${cmd:/bin/get a;b&c}&x=1", seps: ";&", want: []string{"p=${cmd:/bin/get a;b&c}", "x=1"}},
		"only a reference":           {s: "${cmd:/bin/get a;b}", seps: ";", want: []string{"${cmd:/bin/get a;b}"}},
		"unclosed reference is text": {s: "p=${cmd:/bin/get a;b", seps: ";", want: []string{"p=${cmd:/bin/get a", "b"}},
		"span without ':' is text":   {s: "p=a${b;c}", seps: ";", want: []string{"p=a${b", "c}"}},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, slices.Collect(SplitOutsideReferences(test.s, test.seps)))
			if !HasReference(test.s) && len(test.seps) == 1 {
				assert.Equal(t, strings.Split(test.s, test.seps), test.want, "strings.Split")
			}
		})
	}
}

func TestParseQuery(t *testing.T) {
	tests := map[string]struct {
		query string
		want  url.Values
	}{
		"empty":        {query: "", want: url.Values{}},
		"no reference": {query: "a=1&b=%41&a=2", want: url.Values{"a": {"1", "2"}, "b": {"A"}}},
		"reference with '&', ';' and '='": {
			query: "password=${cmd:/usr/bin/get-secret a&b;c=d}&port=1434",
			want:  url.Values{"password": {"${cmd:/usr/bin/get-secret a&b;c=d}"}, "port": {"1434"}},
		},
		"reference with '%' and '+' kept as written": {
			query: "ca=${file:/run/50%+x}&b=%41+c",
			want:  url.Values{"ca": {"${file:/run/50%+x}"}, "b": {"A c"}},
		},
		"key a reference": {query: "${env:KEY}=x", want: url.Values{"${env:KEY}": {"x"}}},
		"span without ':' is text": {
			query: "password=a${b&host=192.0.2.11&c=}",
			want:  url.Values{"password": {"a${b"}, "host": {"192.0.2.11"}, "c": {"}"}},
		},
		"pairs url.ParseQuery skips": {
			query: "${env:A}=1&a;b=2&c=%zz&&d",
			want:  url.Values{"${env:A}": {"1"}, "d": {""}},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, ParseQuery(test.query))
			if !HasReference(test.query) {
				values, _ := url.ParseQuery(test.query)
				assert.Equal(t, values, test.want, "url.ParseQuery")
			}
		})
	}
}

func TestHasReference(t *testing.T) {
	tests := map[string]struct {
		s    string
		want bool
	}{
		"empty":                       {s: "", want: false},
		"plain text":                  {s: "netdata", want: false},
		"a reference":                 {s: "${env:PASSWORD}", want: true},
		"inside text":                 {s: "prod_${env:SUFFIX}_db", want: true},
		"unclosed":                    {s: "a${env:PASSWORD", want: false},
		"'}' before '${' only":        {s: "}a${env", want: false},
		"unclosed, then a reference":  {s: "${a ${env:B}", want: true},
		"span without ':'":            {s: "${PASSWORD}", want: false},
		"span without ':', then one":  {s: "${a}${env:B}", want: true},
		"'$' and braces not adjacent": {s: "$ {a}", want: false},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, HasReference(test.s))
		})
	}
}
