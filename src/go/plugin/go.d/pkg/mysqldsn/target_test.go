// SPDX-License-Identifier: GPL-3.0-or-later

package mysqldsn

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

func TestTarget(t *testing.T) {
	server := func(network, address string) map[string]string {
		return map[string]string{"network": network, "address": address}
	}
	tests := map[string]struct {
		dsn       string
		want      map[string]string
		wantLocal bool
	}{
		"tcp":                 {dsn: "netdata@tcp(192.0.2.10:3306)/", want: server("tcp", "192.0.2.10:3306")},
		"tcp without a port":  {dsn: "netdata@tcp(192.0.2.10)/", want: server("tcp", "192.0.2.10:3306")},
		"tcp6":                {dsn: "netdata@tcp6([2001:db8::1]:3306)/", want: server("tcp6", "[2001:db8::1]:3306")},
		"database and params": {dsn: "u:p@tcp(192.0.2.10:3306)/app?timeout=5s", want: server("tcp", "192.0.2.10:3306")},
		"time zone is not loaded": {
			dsn:  "netdata@tcp(192.0.2.10:3306)/?loc=Nowhere%2FZone",
			want: server("tcp", "192.0.2.10:3306"),
		},
		"bad parameter": {dsn: "netdata@tcp(192.0.2.10:3306)/?parseTime=maybe", want: server("tcp", "192.0.2.10:3306")},
		"password with / and ?": {
			dsn:  "netdata:a/b?c@tcp(192.0.2.10:3306)/app?loc=UTC",
			want: server("tcp", "192.0.2.10:3306"),
		},
		"empty":           {dsn: ""},
		"no slash":        {dsn: "netdata@tcp(192.0.2.10:3306)"},
		"whole reference": {dsn: "${store:vault:mysql:dsn}"},
		"default address": {dsn: "netdata@/", wantLocal: true},
		"localhost":       {dsn: "netdata@tcp(localhost:3306)/", wantLocal: true},
		"loopback":        {dsn: "netdata@tcp(127.0.0.1:3306)/", wantLocal: true},
		"IPv6 loopback":   {dsn: "netdata@tcp([::1]:3306)/", wantLocal: true},
		"port only":       {dsn: "netdata@tcp(:3306)/", wantLocal: true},
		"unix socket":     {dsn: "netdata@unix(/run/mysqld/mysqld.sock)/", wantLocal: true},
		"unix, time zone": {dsn: "netdata@unix(/run/mysqld/mysqld.sock)/?loc=Nowhere%2FZone", wantLocal: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := Target(test.dsn)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got.Input)
		})
	}
}
