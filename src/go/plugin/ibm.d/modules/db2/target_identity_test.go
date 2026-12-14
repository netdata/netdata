// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package db2

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func db2Identity(t *testing.T, dsn string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "dsn: '"+dsn+"'\n")
	for _, value := range identity.Input {
		require.NotContains(t, value, "sentinel", "a credential is part of the identity")
	}
	return identity, err
}

func TestCollector_TargetIdentity(t *testing.T) {
	target := func(host, port, database string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"host": host, "port": port, "database": database}}
	}
	tests := map[string]struct {
		dsn       string
		want      ownershipunit.TargetIdentity
		wantLocal bool
	}{
		"keywords": {
			dsn:  "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;PROTOCOL=TCPIP;UID=monitor;PWD=sentinel",
			want: target("192.0.2.10", "50000", "SAMPLE"),
		},
		"driver, keyword case and spaces": {
			dsn:  "Driver={IBM DB2 ODBC DRIVER}; Database = Sample ; Hostname = DB2.Example. ;Port=50000;Uid=monitor",
			want: target("db2.example", "50000", "SAMPLE"),
		},
		"braced password holding keywords": {
			dsn:  "PWD={sentinel;HOSTNAME=192.0.2.99}}};DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000",
			want: target("192.0.2.10", "50000", "SAMPLE"),
		},
		"IPv6 host": {
			dsn:  "DATABASE=sample;HOSTNAME=2001:DB8::1;PORT=50000",
			want: target("2001:db8::1", "50000", "SAMPLE"),
		},
		// Without DATABASE the client connects to the server's default
		// database, the same on every Agent.
		"no database": {
			dsn:  "HOSTNAME=192.0.2.10;PORT=50000;UID=monitor",
			want: target("192.0.2.10", "50000", ""),
		},
		// The port the client then dials comes from its own configuration,
		// which can differ between Agents.
		"no port":    {dsn: "DATABASE=sample;HOSTNAME=192.0.2.10"},
		"empty port": {dsn: "DATABASE=sample;HOSTNAME=192.0.2.10;PORT="},
		"localhost without a port": {
			dsn:       "DATABASE=sample;HOSTNAME=localhost",
			wantLocal: true,
		},
		"localhost": {
			dsn:       "DATABASE=sample;HOSTNAME=localhost;PORT=50000;PWD=sentinel",
			wantLocal: true,
		},
		"loopback address": {
			dsn:       "DATABASE=sample;HOSTNAME=127.0.0.1;PORT=50000",
			wantLocal: true,
		},
		"catalogued database alias":  {dsn: "DATABASE=sample;UID=monitor;PWD=sentinel"},
		"data source name":           {dsn: "DSN=SAMPLE;UID=monitor;PWD=sentinel"},
		"repeated host":              {dsn: "DATABASE=sample;HOSTNAME=192.0.2.10;HOSTNAME=192.0.2.11;PORT=50000"},
		"unterminated brace":         {dsn: "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;PWD={sentinel"},
		"host as a reference":        {dsn: "DATABASE=sample;HOSTNAME=${env:DB2_HOST};PORT=50000"},
		"port as a reference":        {dsn: "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=${env:DB2_PORT}"},
		"connection string as a ref": {dsn: "${store:vault:db2:dsn}"},
		"no connection string":       {dsn: ""},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := db2Identity(t, test.dsn)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The default configuration has no connection string and declares nothing.
func TestCollector_TargetIdentityDefault(t *testing.T) {
	got, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "{}\n")
	require.NoError(t, err)
	assert.Zero(t, got)
}

// Credentials, the driver, security and collection options do not identify
// the database; its host, port and name do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := db2Identity(t, "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;UID=monitor;PWD=sentinel-a")
	require.NoError(t, err)

	same := map[string]string{
		"credentials":   "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;UID=other;PWD=sentinel-b",
		"driver":        "Driver={IBM DB2 ODBC DRIVER};DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000",
		"security":      "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;Security=SSL;PROTOCOL=TCPIP",
		"keyword order": "PORT=50000;HOSTNAME=192.0.2.10;DATABASE=SAMPLE",
	}
	for name, dsn := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := db2Identity(t, dsn)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	different := map[string]string{
		"host":     "DATABASE=sample;HOSTNAME=192.0.2.11;PORT=50000",
		"port":     "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50001",
		"database": "DATABASE=other;HOSTNAME=192.0.2.10;PORT=50000",
	}
	for name, dsn := range different {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := db2Identity(t, dsn)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}

	t.Run("same/collection options", func(t *testing.T) {
		got, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
			"dsn: DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000\ntimeout: 5s\nmax_db_conns: 2\nupdate_every: 10\n")
		require.NoError(t, err)
		assert.Equal(t, baseline, got)
	})
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
		"dsn: DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;PWD=sentinel\ntimeout: 5s\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity,
		`{"dsn": "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;PWD=sentinel", "timeout": "5s"}`)
	require.NoError(t, err)
	assert.NotZero(t, fromYAML)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := db2Identity(t, "DATABASE=sample;HOSTNAME=192.0.2.10;PORT=50000;UID=monitor;PWD=sentinel")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "ibm.d",
		Module: "db2",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:ibm.d:db2:32aff9ff16e4390c73302f078c93eff3", unit.ID)
}
