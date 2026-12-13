// SPDX-License-Identifier: GPL-3.0-or-later

package pgdsn

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

func TestTarget(t *testing.T) {
	endpoint := func(host, port string) map[string]string {
		return map[string]string{ownershipunit.InputHost: host, ownershipunit.InputPort: port}
	}
	tests := map[string]struct {
		dsn       string
		want      map[string]string
		wantLocal bool
	}{
		"url": {
			dsn:  "postgres://netdata:sentinel-a@192.0.2.10:5433/app",
			want: endpoint("192.0.2.10", "5433"),
		},
		"postgresql scheme": {dsn: "postgresql://192.0.2.10/app", want: endpoint("192.0.2.10", "5432")},
		"url host name":     {dsn: "postgres://DB.Example./app", want: endpoint("db.example", "5432")},
		"url IPv6":          {dsn: "postgres://[2001:DB8::1]/app", want: endpoint("2001:db8::1", "5432")},
		"url IPv6 with a port": {
			dsn:  "postgres://[2001:db8::1]:5433/app",
			want: endpoint("2001:db8::1", "5433"),
		},
		"url host in the query": {
			dsn:  "postgres:///app?host=192.0.2.10&port=5433",
			want: endpoint("192.0.2.10", "5433"),
		},
		"url without a host":          {dsn: "postgres:///app", wantLocal: true},
		"url socket in the query":     {dsn: "postgres:///app?host=/var/run/postgresql", wantLocal: true},
		"url socket in the authority": {dsn: "postgres://%2Fvar%2Frun%2Fpostgresql/app", wantLocal: true},
		"url localhost":               {dsn: "postgres://postgres@localhost:5432/postgres", wantLocal: true},
		"url several hosts":           {dsn: "postgres://192.0.2.10,192.0.2.11/app"},
		"url service":                 {dsn: "postgres:///app?service=main"},
		"url hostaddr":                {dsn: "postgres://db.example/app?hostaddr=192.0.2.10"},
		"url query value with ;": {
			dsn:  "postgres://192.0.2.10/app?application_name=a;b",
			want: endpoint("192.0.2.10", "5432"),
		},
		"url query + is kept": {
			dsn:  "postgres:///app?host=192.0.2.10&application_name=a+b",
			want: endpoint("192.0.2.10", "5432"),
		},
		"url host with spaces":      {dsn: "postgres:// 192.0.2.10 /app", want: endpoint("192.0.2.10", "5432")},
		"url host with inner space": {dsn: "postgres://192.0.2.1 0/app"},
		"url query pair without =":  {dsn: "postgres://192.0.2.10/app?sslmode=require&host"},
		"url query pair with two =": {dsn: "postgres://192.0.2.10/app?options=a=b"},
		"url escaped query host":    {dsn: "postgres:///app?host=%2Fvar%2Frun%2Fpostgresql", wantLocal: true},
		"url text after IPv6 host":  {dsn: "postgres://[2001:db8::1]x/app"},
		"NUL byte":                  {dsn: "host=192.0.2.10\x00"},
		"url several empty hosts":   {dsn: "postgres://,/app", wantLocal: true},
		// The first '@' ends the user information, as in pgx and libpq.
		"url unescaped @ in the password": {dsn: "postgres://netdata:p@ss@192.0.2.10/app"},
		"url unclosed bracket":            {dsn: "postgres://[2001:db8::1/app"},
		"url host a reference":            {dsn: "postgres://netdata@${env:PGHOST}:5432/app"},

		"keywords": {
			dsn:  "host=192.0.2.10 port=5433 user=netdata password=sentinel-a",
			want: endpoint("192.0.2.10", "5433"),
		},
		"keywords spaced": {dsn: "  host = 192.0.2.10   dbname = app  ", want: endpoint("192.0.2.10", "5432")},
		"keywords quoted": {
			dsn:  "password='a b\\' host=192.0.2.11' host='192.0.2.10'",
			want: endpoint("192.0.2.10", "5432"),
		},
		"keywords escaped space": {
			dsn:  "password=a\\ host=192.0.2.11 host=192.0.2.10",
			want: endpoint("192.0.2.10", "5432"),
		},
		"keywords last wins":      {dsn: "host=192.0.2.11 host=192.0.2.10", want: endpoint("192.0.2.10", "5432")},
		"keywords without a host": {dsn: "dbname=app user=netdata", wantLocal: true},
		"keywords socket":         {dsn: "host=/var/run/postgresql dbname=app", wantLocal: true},
		"keywords abstract":       {dsn: "host=@pg dbname=app", wantLocal: true},
		"keywords loopback":       {dsn: "host=127.0.0.1", wantLocal: true},
		"keywords several ports":  {dsn: "host=192.0.2.10 port=5432,5433"},
		"keywords service":        {dsn: "service=main"},
		"keywords unclosed quote": {dsn: "host='192.0.2.10"},
		"keywords without =":      {dsn: "host 192.0.2.10"},
		"keywords reference":      {dsn: "host=${env:PGHOST}"},
		"whole DSN a reference":   {dsn: "${store:vault:postgres:dsn}"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			identity, err := Target(test.dsn)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, identity.Input)
		})
	}
}
