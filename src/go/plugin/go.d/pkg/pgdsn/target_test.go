// SPDX-License-Identifier: GPL-3.0-or-later

package pgdsn

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
)

// clearEnv unsets the libpq variables that can name a server, whatever the
// shell running the tests sets; pgx treats an empty variable as unset.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"PGHOST", "PGPORT", "PGSERVICE"} {
		t.Setenv(name, "")
	}
}

func TestTarget(t *testing.T) {
	clearEnv(t)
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
		// A reference is one value: the '/' and '#' of its path end nothing.
		"url password a store reference": {
			dsn:  "postgresql://postgres:${store+urienc:vault:prod:secret/data/pg#password}@db.example:5433/postgres",
			want: endpoint("db.example", "5433"),
		},
		"url password a file reference": {
			dsn:  "postgres://netdata:${file+urienc:/run/secrets/pg}@192.0.2.10/app",
			want: endpoint("192.0.2.10", "5432"),
		},
		"url password a reference, localhost": {
			dsn:       "postgres://netdata:${file+urienc:/run/secrets/pg}@localhost/app",
			wantLocal: true,
		},
		// libpq ends the user information at the first '@' before a '/' of
		// the resolved DSN, so the '@' in the query ends it here.
		"url '@' after a reference without a path": {
			dsn:  "postgres://192.0.2.10?sslrootcert=${file:/etc/ssl/root.crt}&user=netdata@192.0.2.11",
			want: endpoint("192.0.2.11", "5432"),
		},
		// A reference in a query value is one value: its spaces, '&' and
		// '=' neither split nor fail the query.
		"url query password a command reference": {
			dsn:  "postgres://netdata@192.0.2.10/app?password=${cmd+urienc:/usr/bin/get-secret pg}",
			want: endpoint("192.0.2.10", "5432"),
		},
		"url query password a command reference with '&' and '='": {
			dsn:  "postgres://netdata@192.0.2.10:5433/app?password=${cmd:/usr/bin/get-secret --db=pg&host=192.0.2.11}&sslmode=require",
			want: endpoint("192.0.2.10", "5433"),
		},
		"url query host a command reference": {dsn: "postgres://netdata@/app?host=${cmd:/usr/bin/get-host pg}"},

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
		// A reference in a value is copied whole: a space, quote or
		// backslash inside it ends or escapes nothing.
		"keywords password a command reference": {
			dsn:  "host=192.0.2.10 port=5433 user=netdata password=${cmd:/usr/bin/get-secret pg host=192.0.2.11}",
			want: endpoint("192.0.2.10", "5433"),
		},
		"keywords password a command reference first": {
			dsn:  "password=${cmd:/usr/bin/get-secret pg} host=192.0.2.10",
			want: endpoint("192.0.2.10", "5432"),
		},
		"keywords quoted password a command reference with a quote": {
			dsn:  "password='${cmd:/usr/bin/get-secret 'pg'}' host=192.0.2.10",
			want: endpoint("192.0.2.10", "5432"),
		},
		"keywords password a reference with a backslash": {
			dsn:  "password=${cmd:/usr/bin/get-secret a\\ host=192.0.2.11} host=192.0.2.10",
			want: endpoint("192.0.2.10", "5432"),
		},
		"keywords password a command reference, localhost": {
			dsn:       "host=localhost password=${cmd:/usr/bin/get-secret pg}",
			wantLocal: true,
		},
		"keywords host a command reference": {dsn: "host=${cmd:/usr/bin/get-host pg} port=5432"},
		"keywords port a command reference with ',', localhost": {
			dsn:       "host=localhost port='${cmd:/usr/bin/get-port a,b}'",
			wantLocal: true,
		},
		// The resolver replaces the reference before libpq reads the escape.
		"keywords escaped reference": {
			dsn:  "host=192.0.2.10 password=\\${cmd:/usr/bin/get-secret a=1 host=192.0.2.11 b=}",
			want: endpoint("192.0.2.10", "5432"),
		},
		// The resolver leaves a span without ':' as text, so libpq splits it.
		"keywords span without ':' is text": {
			dsn:  "host=192.0.2.10 password=a${b host=192.0.2.11 c=}",
			want: endpoint("192.0.2.11", "5432"),
		},
		"url query span without ':' is text": {
			dsn:  "postgres://192.0.2.10:5432/db?password=a${b&host=192.0.2.11&c=}",
			want: endpoint("192.0.2.11", "5432"),
		},
		// A key that holds a reference could set the host.
		"keywords key a reference":                   {dsn: "${env:PGKEY}=192.0.2.10"},
		"keywords key a reference with '='":          {dsn: "host=192.0.2.10 ${cmd:/usr/bin/get-key--a=b}=c"},
		"keywords setting a reference without a key": {dsn: "host=192.0.2.10 ${env:PGEXTRA}"},
		"url query key a reference":                  {dsn: "postgres://netdata@/app?${env:PGKEY}=192.0.2.10"},
		"whole DSN a reference":                      {dsn: "${store:vault:postgres:dsn}"},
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

func TestTargetEnvironment(t *testing.T) {
	endpoint := func(host, port string) map[string]string {
		return map[string]string{ownershipunit.InputHost: host, ownershipunit.InputPort: port}
	}
	tests := map[string]struct {
		env       map[string]string
		dsn       string
		want      map[string]string
		wantLocal bool
	}{
		"PGPORT, no port":             {env: map[string]string{"PGPORT": "6432"}, dsn: "host=192.0.2.10"},
		"PGPORT, URL without a port":  {env: map[string]string{"PGPORT": "6432"}, dsn: "postgres://192.0.2.10/app"},
		"PGPORT, URL with empty port": {env: map[string]string{"PGPORT": "6432"}, dsn: "postgres://192.0.2.10:/app"},
		"PGSERVICE, no port":          {env: map[string]string{"PGSERVICE": "db"}, dsn: "host=192.0.2.10"},
		"PGHOST, no host":             {env: map[string]string{"PGHOST": "192.0.2.10"}, dsn: "port=5433"},
		"PGHOST, URL without a host":  {env: map[string]string{"PGHOST": "192.0.2.10"}, dsn: "postgres:///app"},
		"PGSERVICE, no host":          {env: map[string]string{"PGSERVICE": "db"}, dsn: "port=5433"},
		// A key the DSN sets, even empty, takes precedence over the environment.
		"PGPORT, port set": {
			env:  map[string]string{"PGPORT": "6432"},
			dsn:  "host=192.0.2.10 port=5433",
			want: endpoint("192.0.2.10", "5433"),
		},
		"PGPORT, empty port set": {
			env:  map[string]string{"PGPORT": "6432"},
			dsn:  "host=192.0.2.10 port=",
			want: endpoint("192.0.2.10", "5432"),
		},
		"PGPORT, port in the URL query": {
			env:  map[string]string{"PGPORT": "6432"},
			dsn:  "postgres://192.0.2.10/app?port=5433",
			want: endpoint("192.0.2.10", "5433"),
		},
		"PGSERVICE, host and port set": {
			env:  map[string]string{"PGSERVICE": "db"},
			dsn:  "host=192.0.2.10 port=5433",
			want: endpoint("192.0.2.10", "5433"),
		},
		"PGHOST, host set": {
			env:  map[string]string{"PGHOST": "192.0.2.11", "PGPORT": "6432"},
			dsn:  "host=192.0.2.10 port=5433",
			want: endpoint("192.0.2.10", "5433"),
		},
		"PGHOST, empty host set": {
			env:       map[string]string{"PGHOST": "192.0.2.10"},
			dsn:       "host='' port=5433",
			wantLocal: true,
		},
		"PGPORT, localhost":     {env: map[string]string{"PGPORT": "6432"}, dsn: "host=localhost", wantLocal: true},
		"PGPORT, socket":        {env: map[string]string{"PGPORT": "6432"}, dsn: "host=/run/postgresql", wantLocal: true},
		"PGPORT alone, no host": {env: map[string]string{"PGPORT": "6432"}, dsn: "", wantLocal: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			clearEnv(t)
			for key, value := range test.env {
				t.Setenv(key, value)
			}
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
