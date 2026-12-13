// SPDX-License-Identifier: GPL-3.0-or-later

package proxysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func proxysqlIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"tcp": {
			config: "dsn: 'stats:sentinel-a@tcp(192.0.2.10:6032)/'\n",
			want:   map[string]string{"network": "tcp", "address": "192.0.2.10:6032"},
		},
		"tcp without a port": {
			config: "dsn: 'stats@tcp(192.0.2.10)/'\n",
			want:   map[string]string{"network": "tcp", "address": "192.0.2.10:3306"},
		},
		"default DSN":           {config: "{}\n", wantLocal: true},
		"localhost":             {config: "dsn: 'stats@tcp(localhost:6032)/'\n", wantLocal: true},
		"unix socket":           {config: "dsn: 'stats@unix(/run/proxysql/admin.sock)/'\n", wantLocal: true},
		"whole DSN a reference": {config: "dsn: '${store:vault:proxysql:dsn}'\n"},
		"no DSN":                {config: "dsn: ''\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := proxysqlIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// User, password and parameters do not identify the admin interface; its network and address do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := proxysqlIdentity(t, "dsn: 'stats:sentinel-a@tcp(192.0.2.10:6032)/'\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"credentials": "dsn: 'admin:sentinel-b@tcp(192.0.2.10:6032)/'\n",
		"parameters":  "dsn: 'stats@tcp(192.0.2.10:6032)/?timeout=5s'\n",
		"time zone":   "dsn: 'stats@tcp(192.0.2.10:6032)/?loc=Nowhere%2FZone'\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := proxysqlIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host": "dsn: 'stats@tcp(192.0.2.11:6032)/'\n",
		"port": "dsn: 'stats@tcp(192.0.2.10:6033)/'\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := proxysqlIdentity(t, config)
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
		"dsn: 'stats:sentinel-a@tcp(192.0.2.10:6032)/'\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"dsn": "stats:sentinel-a@tcp(192.0.2.10:6032)/"}`,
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
		"dsn: 'stats:sentinel-a@tcp(192.0.2.10:6032)/'\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "proxysql",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:proxysql:55ffb4cb58a9a7e2e5e51b5958c3ed0b", unit.ID)
}
