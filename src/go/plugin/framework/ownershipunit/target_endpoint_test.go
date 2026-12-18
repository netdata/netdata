// SPDX-License-Identifier: GPL-3.0-or-later

package ownershipunit

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func endpoint(host, port string) TargetIdentity {
	return TargetIdentity{
		Input: map[string]string{InputHost: host, InputPort: port},
	}
}

func TestURLTarget(t *testing.T) {
	tests := map[string]struct {
		raw          string
		defaultPorts map[string]int
		want         TargetIdentity
		wantLocal    bool
	}{
		"explicit port":      {raw: "http://192.0.2.10:8080/metrics", want: endpoint("192.0.2.10", "8080")},
		"http default port":  {raw: "http://192.0.2.10/metrics", want: endpoint("192.0.2.10", "80")},
		"https default port": {raw: "https://target.example/", want: endpoint("target.example", "443")},
		"collector default port": {
			raw:          "redis://target.example",
			defaultPorts: map[string]int{"redis": 6379},
			want:         endpoint("target.example", "6379"),
		},
		"collector replaces a default": {
			raw:          "http://target.example",
			defaultPorts: map[string]int{"http": 8080},
			want:         endpoint("target.example", "8080"),
		},
		"scheme without a default":   {raw: "ldap://target.example", want: endpoint("target.example", "")},
		"scheme is case-insensitive": {raw: "HTTPS://target.example", want: endpoint("target.example", "443")},
		"host case and trailing dot": {raw: "http://Target.Example.:80/", want: endpoint("target.example", "80")},
		"port leading zero":          {raw: "http://target.example:080/", want: endpoint("target.example", "80")},
		"userinfo, query and fragment": {
			raw:  "https://user:sentinel@target.example:8443/p?token=sentinel#f",
			want: endpoint("target.example", "8443"),
		},
		"IPv6": {raw: "http://[2001:db8::1]:8080/", want: endpoint("2001:db8::1", "8080")},
		"IPv4-mapped IPv6": {
			raw:  "http://[::ffff:192.0.2.10]:8080/",
			want: endpoint("192.0.2.10", "8080"),
		},
		"surrounding spaces":       {raw: "  http://192.0.2.10:8080  ", want: endpoint("192.0.2.10", "8080")},
		"no URL falls back":        {raw: ""},
		"whole URL as a reference": {raw: "${env:TARGET_URL}"},
		// The command's arguments do not say what URL it prints.
		"whole URL as a command reference": {raw: "${cmd:/usr/bin/get-url http://localhost:8080}"},
		"reference in the host":            {raw: "http://${env:TARGET_HOST}:8080/"},
		"opaque URL falls back":            {raw: "target.example:8080"},
		"does not parse falls back":        {raw: "http://target.example:port/"},
		"port out of range falls back":     {raw: "http://target.example:70000/"},
		"reference in the port":            {raw: "http://192.0.2.10:${env:PORT}/"},
		"localhost, port a reference":      {raw: "http://localhost:${env:PORT}/", wantLocal: true},
		"loopback, port a reference":       {raw: "http://user:p@127.0.0.1:${env:PORT}/x", wantLocal: true},
		"loopback name in /etc/hosts":      {raw: "http://localhost.localdomain:8080/", wantLocal: true},
		"IPv6 loopback name":               {raw: "http://ip6-localhost/", wantLocal: true},
		"localhost":                        {raw: "http://localhost:8080/", wantLocal: true},
		"empty host":                       {raw: "http://:8080/", wantLocal: true},
		"empty host, port a reference":     {raw: "http://:${env:PORT}/", wantLocal: true},
		"user, empty host, port a ref":     {raw: "http://user@:${env:PORT}/x", wantLocal: true},
		"localhost, any case":              {raw: "http://LocalHost./", wantLocal: true},
		"localhost subdomain":              {raw: "http://app.localhost/", wantLocal: true},
		"IPv4 loopback":                    {raw: "http://127.0.0.2:8080/", wantLocal: true},
		"IPv6 loopback":                    {raw: "http://[::1]:8080/", wantLocal: true},
		"IPv4-mapped loopback":             {raw: "http://[::ffff:127.0.0.1]/", wantLocal: true},
		"unspecified address":              {raw: "http://0.0.0.0:8080/", wantLocal: true},
		"unix socket":                      {raw: "unix:///run/app.sock", wantLocal: true},
		"file":                             {raw: "file:///var/lib/app/status.json", wantLocal: true},
		"unix socket a reference":          {raw: "unix://${env:SOCKET_PATH}", wantLocal: true},
		"unix socket a file reference":     {raw: "unix://${file:/run/secret}", wantLocal: true},
		"file a reference":                 {raw: "file://${env:STATUS_PATH}", wantLocal: true},
		"unix socket, any case":            {raw: "UNIX://${env:SOCKET_PATH}", wantLocal: true},
		"local host name is not a name":    {raw: "http://localhost.example/", want: endpoint("localhost.example", "80")},
		"reference in user information": {
			raw:  "http://netdata:${env+urienc:PASSWORD}@192.0.2.10:9001/RPC2",
			want: endpoint("192.0.2.10", "9001"),
		},
		"file reference in user information": {
			raw:  "https://netdata:${file+urienc:/run/secrets/password}@Target.Example/status",
			want: endpoint("target.example", "443"),
		},
		"store reference with '#' as the user": {
			raw:  "http://${store+urienc:vault:prod:secret/data/app#token}@192.0.2.10:8080/?q#f",
			want: endpoint("192.0.2.10", "8080"),
		},
		"command reference with '@' in user information": {
			raw:  "http://netdata:${cmd:/usr/bin/get-secret app@vault}@192.0.2.10:8080/",
			want: endpoint("192.0.2.10", "8080"),
		},
		"user information that does not parse": {
			raw:  "http://net data@192.0.2.10:8080/",
			want: endpoint("192.0.2.10", "8080"),
		},
		"'@' in the path is not user information": {
			raw:  "http://netdata:${env:PASSWORD}@192.0.2.10:8080/a@b",
			want: endpoint("192.0.2.10", "8080"),
		},
		"reference in user information and the host": {raw: "http://u:${env:PASSWORD}@${env:TARGET_HOST}:8080/"},
		"reference in user information and the port": {raw: "http://u:${env:PASSWORD}@192.0.2.10:${env:PORT}/"},
		// The '/' of an unclosed "${" is URL syntax, as for the resolver,
		// which leaves such text unresolved.
		"unclosed reference is plain text": {raw: "http://u:${env:PASSWORD/x@192.0.2.10:8080/"},
		"reference in user information, localhost": {
			raw:       "http://netdata:${env+urienc:PASSWORD}@localhost:9001/RPC2",
			wantLocal: true,
		},
		"file reference in user information, loopback": {
			raw:       "http://netdata:${file+urienc:/run/secrets/password}@127.0.0.1:9001/",
			wantLocal: true,
		},
		"file reference in user information, localhost, port a reference": {
			raw:       "http://u:${file:/run/secrets/password}@localhost:${env:PORT}/",
			wantLocal: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := URLTarget(test.raw, test.defaultPorts)
			if test.wantLocal {
				require.ErrorIs(t, err, ErrLocalTarget)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestParseURL(t *testing.T) {
	tests := map[string]struct {
		raw       string
		wantHost  string
		wantPath  string
		wantQuery string
		wantFrag  string
		wantFail  bool
	}{
		"parses as url.Parse": {
			raw:       "oracle://user:password@192.0.2.10:1521/service?SID=orcl",
			wantHost:  "192.0.2.10:1521",
			wantPath:  "/service",
			wantQuery: "SID=orcl",
		},
		"reference in user information": {
			raw:       "sqlserver://sa:${store+urienc:vault:prod:secret/db#password}@192.0.2.10:1433?database=app",
			wantHost:  "192.0.2.10:1433",
			wantQuery: "database=app",
		},
		"reference in user information, no path": {
			raw:      "redis://:${env+urienc:PASSWORD}@",
			wantHost: "",
		},
		// A '?' or '#' inside a reference ends neither the path nor the
		// query, as the reference resolves first.
		"query a store reference with '#'": {
			raw:       "sqlserver://192.0.2.10:1433?password=${store:vault:prod:secret/mssql#password}&port=1434",
			wantHost:  "192.0.2.10:1433",
			wantQuery: "password=${store:vault:prod:secret/mssql#password}&port=1434",
		},
		"path a reference with '?'": {
			raw:       "oracle://192.0.2.10:1521/${cmd:/usr/bin/get-service --name=a?b}?SID=orcl",
			wantHost:  "192.0.2.10:1521",
			wantPath:  "/${cmd:/usr/bin/get-service --name=a?b}",
			wantQuery: "SID=orcl",
		},
		"path a reference with '%'": {
			raw:      "http://192.0.2.10/status/${file:/run/50%full}",
			wantHost: "192.0.2.10",
			wantPath: "/status/${file:/run/50%full}",
		},
		"path escapes around a reference": {
			raw:      "http://192.0.2.10/a%20b/${env:NAME}",
			wantHost: "192.0.2.10",
			wantPath: "/a b/${env:NAME}",
		},
		"fragment a reference": {
			raw:      "http://192.0.2.10/status#${env:ANCHOR}?x",
			wantHost: "192.0.2.10",
			wantPath: "/status",
			wantFrag: "${env:ANCHOR}?x",
		},
		"references in user information and query": {
			raw:       "sqlserver://sa:${env+urienc:PASSWORD}@192.0.2.10?app=${cmd:/usr/bin/get-app a&b}",
			wantHost:  "192.0.2.10",
			wantQuery: "app=${cmd:/usr/bin/get-app a&b}",
		},
		"reference in the host":                   {raw: "http://${env:HOST}/status?x=${env:X}", wantFail: true},
		"does not parse without user information": {raw: "http://u:${env:PASSWORD}@192.0.2.10:${env:PORT}/", wantFail: true},
		"does not parse, no user information":     {raw: "http://192.0.2.10:port/", wantFail: true},
		"whole URL as a reference":                {raw: "${env:TARGET_URL}", wantFail: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			u, ok := ParseURL(test.raw)
			if test.wantFail {
				assert.False(t, ok)
				assert.Nil(t, u)
				return
			}
			require.True(t, ok)
			assert.Nil(t, u.User)
			assert.Equal(t, test.wantHost, u.Host)
			assert.Equal(t, test.wantPath, u.Path)
			assert.Equal(t, test.wantQuery, u.RawQuery)
			assert.Equal(t, test.wantFrag, u.Fragment)
		})
	}
}

func TestAddressTarget(t *testing.T) {
	tests := map[string]struct {
		address     string
		defaultPort int
		want        TargetIdentity
		wantLocal   bool
	}{
		"host and port": {address: "192.0.2.10:6379", want: endpoint("192.0.2.10", "6379")},
		"default port": {
			address:     "target.example",
			defaultPort: 6379,
			want:        endpoint("target.example", "6379"),
		},
		"empty port uses default": {
			address:     "target.example:",
			defaultPort: 6379,
			want:        endpoint("target.example", "6379"),
		},
		"no port and no default":     {address: "target.example", want: endpoint("target.example", "")},
		"host case and trailing dot": {address: "Target.Example.:6379", want: endpoint("target.example", "6379")},
		"port leading zero":          {address: "target.example:06379", want: endpoint("target.example", "6379")},
		"IPv6 with port":             {address: "[2001:db8::1]:6379", want: endpoint("2001:db8::1", "6379")},
		"IPv6 in brackets": {
			address:     "[2001:db8::1]",
			defaultPort: 6379,
			want:        endpoint("2001:db8::1", "6379"),
		},
		"bare IPv6 starting with ::": {
			address:     "::2",
			defaultPort: 8953,
			want:        endpoint("::2", "8953"),
		},
		"bare IPv4-mapped IPv6": {
			address:     "::ffff:192.0.2.10",
			defaultPort: 8953,
			want:        endpoint("192.0.2.10", "8953"),
		},
		"bare unspecified IPv6": {address: "::", defaultPort: 8953, wantLocal: true},
		// An IPv6 address with a port needs brackets: this one cannot be read,
		// so it declares nothing.
		"bare IPv6 loopback, port a reference": {
			address:     "::1:${env:PORT}",
			defaultPort: 8953,
		},
		"bare IPv6": {
			address:     "2001:db8::1",
			defaultPort: 6379,
			want:        endpoint("2001:db8::1", "6379"),
		},
		"IPv4-mapped IPv6":             {address: "[::ffff:192.0.2.10]:6379", want: endpoint("192.0.2.10", "6379")},
		"surrounding spaces":           {address: " 192.0.2.10:6379 ", want: endpoint("192.0.2.10", "6379")},
		"no address falls back":        {address: ""},
		"reference falls back":         {address: "${env:TARGET_ADDRESS}"},
		"reference in the port":        {address: "192.0.2.10:${env:PORT}"},
		"port not a number":            {address: "192.0.2.10:redis"},
		"port out of range":            {address: "192.0.2.10:70000"},
		"too many colons":              {address: "target.example:1:2"},
		"unbalanced bracket":           {address: "[2001:db8::1", defaultPort: 6379},
		"tcp prefix":                   {address: "tcp://192.0.2.10:6379", want: endpoint("192.0.2.10", "6379")},
		"udp prefix":                   {address: "udp://192.0.2.10:123", want: endpoint("192.0.2.10", "123")},
		"other scheme falls back":      {address: "http://192.0.2.10:6379"},
		"tcp prefix, localhost":        {address: "tcp://localhost:6379", wantLocal: true},
		"localhost, port a reference":  {address: "localhost:${env:PORT}", wantLocal: true},
		"localhost, port a name":       {address: "localhost:redis", wantLocal: true},
		"loopback name in /etc/hosts":  {address: "localhost4.localdomain4:6379", wantLocal: true},
		"IPv6 loopback name":           {address: "ip6-loopback", wantLocal: true},
		"localhost":                    {address: "localhost:6379", wantLocal: true},
		"empty host":                   {address: ":6379", wantLocal: true},
		"empty host, port a reference": {address: ":${env:PORT}", wantLocal: true},
		"localhost without a port":     {address: "LOCALHOST", wantLocal: true},
		"IPv4 loopback":                {address: "127.0.0.1:6379", wantLocal: true},
		"IPv6 loopback":                {address: "[::1]:6379", wantLocal: true},
		"bare IPv6 loopback":           {address: "::1", wantLocal: true},
		"unspecified address":          {address: "[::]:6379", wantLocal: true},
		"socket path":                  {address: "/run/redis/redis.sock", wantLocal: true},
		"unix socket":                  {address: "unix:///run/redis/redis.sock", wantLocal: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := AddressTarget(test.address, test.defaultPort)
			if test.wantLocal {
				require.ErrorIs(t, err, ErrLocalTarget)
				assert.Zero(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// A URL and an address naming one endpoint declare one target, so a
// collector that accepts both keeps its unit when the user switches.
func TestEndpointTargetsAgree(t *testing.T) {
	fromURL, err := URLTarget("http://192.0.2.10:8080/status", nil)
	require.NoError(t, err)
	fromAddress, err := AddressTarget("192.0.2.10:8080", 0)
	require.NoError(t, err)
	assert.Equal(t, fromURL, fromAddress)
}

// The endpoint input is a compatibility contract between Agent versions.
func TestEndpointTargetUnit(t *testing.T) {
	identity, err := URLTarget("https://user:sentinel@192.0.2.10:8443/path", nil)
	require.NoError(t, err)

	unit, shared, err := Resolve(Job{
		Plugin: "go.d",
		Module: "example",
		Name:   "primary",
		Option: &Option{
			Enabled: new(true),
		},
	}, func() (TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:example:d8d42c1cd6ef1cd5470a4fd5cbea886a", unit.ID)
}

// A local target fails a shared job unless the job names its unit.
func TestLocalTargetResolution(t *testing.T) {
	declare := func() (TargetIdentity, error) { return URLTarget("http://127.0.0.1:8080/", nil) }
	job := func(option Option) Job {
		return Job{
			Plugin: "go.d",
			Module: "example",
			Name:   "local",
			Option: &option,
		}
	}

	_, _, err := Resolve(job(Option{
		Enabled: new(true),
	}), declare)
	require.ErrorIs(t, err, ErrLocalTarget)

	unit, shared, err := Resolve(job(Option{
		Name: "local-app",
	}), declare)
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "manual:local-app", unit.ID)
}
