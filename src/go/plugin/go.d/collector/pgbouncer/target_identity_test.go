// SPDX-License-Identifier: GPL-3.0-or-later

package pgbouncer

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func pgbouncerIdentity(t *testing.T, config string) (map[string]string, error) {
	t.Helper()
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, config)
	return identity.Input, err
}

// clearPGEnv unsets the libpq variables that can name a server, whatever the
// shell running the tests sets, so the DSN alone decides the target.
func clearPGEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"PGHOST", "PGPORT", "PGSERVICE"} {
		t.Setenv(name, "")
	}
}

func TestCollector_TargetIdentity(t *testing.T) {
	clearPGEnv(t)
	tests := map[string]struct {
		config    string
		want      map[string]string
		wantLocal bool
	}{
		"url": {
			config: "dsn: postgres://netdata:sentinel-a@192.0.2.10:6432/pgbouncer\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "6432"},
		},
		"keywords": {
			config: "dsn: 'host=192.0.2.10 port=6432 dbname=pgbouncer user=netdata password=sentinel-a'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "6432"},
		},
		"url without a port": {
			config: "dsn: postgres://netdata@192.0.2.10/pgbouncer\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "5432"},
		},
		"default DSN":           {config: "{}\n", wantLocal: true},
		"socket directory":      {config: "dsn: 'host=/var/run/postgresql dbname=pgbouncer'\n", wantLocal: true},
		"several hosts":         {config: "dsn: postgres://192.0.2.10,192.0.2.11/pgbouncer\n"},
		"whole DSN a reference": {config: "dsn: '${store:vault:postgres:dsn}'\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := pgbouncerIdentity(t, test.config)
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
	clearPGEnv(t)
	baseline, err := pgbouncerIdentity(t, "dsn: postgres://netdata:sentinel-a@192.0.2.10:6432/pgbouncer\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"credentials":             "dsn: postgres://monitor:sentinel-b@192.0.2.10:6432/pgbouncer\n",
		"database and parameters": "dsn: postgres://netdata@192.0.2.10:6432/app?sslmode=require\n",
		"keyword form":            "dsn: 'host=192.0.2.10 port=6432 user=netdata'\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := pgbouncerIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host": "dsn: postgres://netdata@192.0.2.11:6432/pgbouncer\n",
		"port": "dsn: postgres://netdata@192.0.2.10:6433/pgbouncer\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := pgbouncerIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	clearPGEnv(t)
	fromYAML, err := ownershipunittest.FromYAML(
		t,
		New().TargetIdentity,
		"dsn: postgres://netdata:sentinel-a@192.0.2.10:6432/pgbouncer\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"dsn": "postgres://netdata:sentinel-a@192.0.2.10:6432/pgbouncer"}`,
	)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	clearPGEnv(t)
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	clearPGEnv(t)
	identity, err := ownershipunittest.FromYAML(
		t,
		New().TargetIdentity,
		"dsn: postgres://netdata:sentinel-a@192.0.2.10:6432/pgbouncer\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "pgbouncer",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:pgbouncer:3a288d86b73be557eff584865d6c9a5a", unit.ID)
}
