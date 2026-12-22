// SPDX-License-Identifier: GPL-3.0-or-later

package dbdriver

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseODBCAttributes(t *testing.T) {
	tests := map[string]struct {
		dsn    string
		want   ODBCAttributes
		wantOK bool
	}{
		"empty": {dsn: "", want: ODBCAttributes{}, wantOK: true},
		"keywords": {
			dsn:    "HOSTNAME=192.0.2.10;PORT=50000",
			want:   ODBCAttributes{"HOSTNAME": {"192.0.2.10"}, "PORT": {"50000"}},
			wantOK: true,
		},
		"keyword case and spaces": {
			dsn:    " hostName = 192.0.2.10 ;Port=50000;",
			want:   ODBCAttributes{"HOSTNAME": {"192.0.2.10"}, "PORT": {"50000"}},
			wantOK: true,
		},
		"pair without =": {
			dsn:    "HOSTNAME=192.0.2.10;junk",
			want:   ODBCAttributes{"HOSTNAME": {"192.0.2.10"}},
			wantOK: true,
		},
		"repeated keyword keeps every value": {
			dsn:    "SYSTEM=192.0.2.10;system=192.0.2.11",
			want:   ODBCAttributes{"SYSTEM": {"192.0.2.10", "192.0.2.11"}},
			wantOK: true,
		},
		"braced value holds ; and =": {
			dsn:    "PWD={a;HOSTNAME=192.0.2.11};HOSTNAME=192.0.2.10",
			want:   ODBCAttributes{"PWD": {"a;HOSTNAME=192.0.2.11"}, "HOSTNAME": {"192.0.2.10"}},
			wantOK: true,
		},
		"braced value kept as written": {
			dsn:    "Driver= { IBM DB2 ODBC DRIVER } ;PORT=1",
			want:   ODBCAttributes{"DRIVER": {" IBM DB2 ODBC DRIVER "}, "PORT": {"1"}},
			wantOK: true,
		},
		"}} is a brace": {dsn: "PWD={a}}b}", want: ODBCAttributes{"PWD": {"a}b"}}, wantOK: true},
		"text after the closing brace is dropped": {
			dsn:    "PWD={a}x;PORT=1",
			want:   ODBCAttributes{"PWD": {"a"}, "PORT": {"1"}},
			wantOK: true,
		},
		"unterminated brace":    {dsn: "HOSTNAME=192.0.2.10;PWD={a;PORT=1"},
		"unterminated after }}": {dsn: "PWD={a}}"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := ParseODBCAttributes(tc.dsn)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestODBCAttributes_Single(t *testing.T) {
	attrs := ODBCAttributes{"PORT": {"50000"}, "SYSTEM": {"192.0.2.10", "192.0.2.11"}}

	tests := map[string]struct {
		keyword string
		want    string
		wantOK  bool
	}{
		"given once": {keyword: "PORT", want: "50000", wantOK: true},
		"absent":     {keyword: "HOSTNAME", want: "", wantOK: true},
		"repeated":   {keyword: "SYSTEM", want: "", wantOK: false},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := attrs.Single(tc.keyword)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantOK, ok)
		})
	}
}
