// SPDX-License-Identifier: GPL-3.0-or-later

package mssql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func mssqlIdentity(t *testing.T, config string) (map[string]string, error) {
	t.Helper()
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, config)
	return identity.Input, err
}

func TestCollector_TargetIdentity(t *testing.T) {
	tests := map[string]struct {
		config    string
		want      map[string]string
		wantLocal bool
	}{
		"url": {
			config: "dsn: sqlserver://netdata:sentinel-a@192.0.2.10:1433?database=master\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1433"},
		},
		"url default port": {
			config: "dsn: sqlserver://netdata@192.0.2.10\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1433"},
		},
		"url password a reference": {
			config: "dsn: 'sqlserver://netdata:${env+urienc:MSSQL_PASSWORD}@192.0.2.10:1433?database=master'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1433"},
		},
		"url password a file reference, instance": {
			config: "dsn: 'sqlserver://netdata:${file+urienc:/run/secrets/mssql}@192.0.2.10/SQLEXPRESS'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "", "instance": "sqlexpress"},
		},
		"url password a reference, localhost": {
			config:    "dsn: 'sqlserver://netdata:${env+urienc:MSSQL_PASSWORD}@localhost:1433'\n",
			wantLocal: true,
		},
		// A reference in an ADO value is one value: its ';', '=', ',' and
		// '"' split nothing.
		"ado password a command reference": {
			config: "dsn: 'server=192.0.2.10,1434;user id=netdata;password=${cmd:/usr/bin/get-secret \"mssql\";server=192.0.2.11}'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1434"},
		},
		// The resolver leaves a span without ':' as text, so the driver splits it.
		"ado span without ':' is text": {
			config: "dsn: 'server=192.0.2.10;password=a${b;server=192.0.2.11;c=}'\n",
			want:   map[string]string{"host": "192.0.2.11", "port": "1433"},
		},
		"ado password a command reference, local": {
			config:    "dsn: 'server=(local);password=${cmd:/usr/bin/get-secret a;b}'\n",
			wantLocal: true,
		},
		"ado server a command reference with ','": {
			config: "dsn: 'server=${cmd:/usr/bin/get-host a,b};user id=netdata'\n",
		},
		"ado part a reference": {
			config: "dsn: 'server=192.0.2.10;${env:MSSQL_EXTRA}'\n",
		},
		"url query password a store reference, then a port": {
			config: "dsn: 'sqlserver://netdata@192.0.2.10?password=${store:vault:prod:secret/mssql#password}&port=1434'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1434"},
		},
		"url query key a reference": {
			config: "dsn: 'sqlserver://netdata@192.0.2.10?${env:MSSQL_KEY}=1434'\n",
		},
		// The authority names the server, so a local host is local whatever the port.
		"url query key a reference, localhost": {
			config:    "dsn: 'sqlserver://netdata@localhost?${env:MSSQL_KEY}=1434'\n",
			wantLocal: true,
		},
		"url port a reference, localhost": {
			config:    "dsn: 'sqlserver://netdata@localhost:${env:MSSQL_PORT}'\n",
			wantLocal: true,
		},
		"url port a reference": {
			config: "dsn: 'sqlserver://netdata@192.0.2.10:${env:MSSQL_PORT}'\n",
		},
		"url quoted value, localhost": {
			config:    "dsn: 'sqlserver://netdata@localhost?app+name=\"netdata\"'\n",
			wantLocal: true,
		},
		"ado instance a reference": {
			config: "dsn: 'server=192.0.2.10\\${env:MSSQL_INSTANCE};user id=netdata'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "", "instance": "${env:MSSQL_INSTANCE}"},
		},
		"url instance": {
			config: "dsn: sqlserver://netdata@192.0.2.10/SQLEXPRESS\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "", "instance": "sqlexpress"},
		},
		"ado": {
			config: "dsn: 'server=192.0.2.10;user id=netdata;password=sentinel-a'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1433"},
		},
		"ado port in server": {
			config: "dsn: 'Data Source=tcp:192.0.2.10,1533;User ID=netdata'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1533"},
		},
		"ado port key": {
			config: "dsn: 'server=192.0.2.10;port=1533'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1533"},
		},
		"url port in the query": {
			config: "dsn: sqlserver://netdata@192.0.2.10?Port=1533\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1533"},
		},
		"url port twice": {config: "dsn: sqlserver://netdata@192.0.2.10:1433?port=1533\n"},
		"url admin":      {config: "dsn: sqlserver://netdata@192.0.2.10?protocol=admin\n"},
		"ado later port wins": {
			config: "dsn: 'server=192.0.2.10,1433;port=1533'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1533"},
		},
		// The driver asks the SQL Browser for the instance's port when the
		// numeric port is zero, as when it is omitted.
		"ado zero port keeps the instance": {
			config: "dsn: 'server=192.0.2.10\\A;port=0'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "", "instance": "a"},
		},
		"url zero port keeps the instance": {
			config: "dsn: sqlserver://netdata@192.0.2.10:0/A\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "", "instance": "a"},
		},
		"url zero port in the query keeps the instance": {
			config: "dsn: sqlserver://netdata@192.0.2.10/A?port=00\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "", "instance": "a"},
		},
		"zero port without an instance uses the default": {
			config: "dsn: 'server=192.0.2.10;port=0'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1433"},
		},
		"a port leaves out the instance": {
			config: "dsn: sqlserver://netdata@192.0.2.10:1533/SQLEXPRESS\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1533"},
		},
		"ado instance": {
			config: "dsn: 'server=DB.Example\\Reporting'\n",
			want:   map[string]string{"host": "db.example", "port": "", "instance": "reporting"},
		},
		"default DSN":           {config: "{}\n", wantLocal: true},
		"dot":                   {config: "dsn: 'server=.\\SQLEXPRESS'\n", wantLocal: true},
		"(local)":               {config: "dsn: 'server=(local)'\n", wantLocal: true},
		"shared memory":         {config: "dsn: 'server=lpc:db'\n", wantLocal: true},
		"named pipe":            {config: "dsn: 'server=np:\\\\192.0.2.10\\pipe\\sql\\query'\n"},
		"odbc":                  {config: "dsn: 'odbc:server=192.0.2.10'\n"},
		"quoted values":         {config: "dsn: 'server=192.0.2.10;password=\"a;server=192.0.2.11\"'\n"},
		"whole DSN a reference": {config: "dsn: '${store:vault:mssql:dsn}'\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := mssqlIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials, the database and the form of the DSN do not identify the server.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := mssqlIdentity(t, "dsn: sqlserver://netdata:sentinel-a@192.0.2.10:1433?database=master\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"credentials":  "dsn: sqlserver://monitor:sentinel-b@192.0.2.10:1433\n",
		"default port": "dsn: sqlserver://netdata@192.0.2.10\n",
		"ado form":     "dsn: 'Server=192.0.2.10,1433;Database=app;User ID=netdata;Password=sentinel-b'\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := mssqlIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host":     "dsn: sqlserver://netdata@192.0.2.11:1433\n",
		"port":     "dsn: sqlserver://netdata@192.0.2.10:1434\n",
		"instance": "dsn: sqlserver://netdata@192.0.2.10/APP\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := mssqlIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(
		t,
		New().TargetIdentity,
		"dsn: sqlserver://netdata:sentinel-a@192.0.2.10:1433?database=master\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"dsn": "sqlserver://netdata:sentinel-a@192.0.2.10:1433?database=master"}`,
	)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ownershipunittest.FromYAML(
		t,
		New().TargetIdentity,
		"dsn: sqlserver://netdata:sentinel-a@192.0.2.10:1433?database=master\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "mssql",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:mssql:3f009fe863017bec90331aea3d97bc12", unit.ID)
}
