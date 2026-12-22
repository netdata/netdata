// SPDX-License-Identifier: GPL-3.0-or-later

package mysql

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func mysqlTargetIdentity(t *testing.T, config string) ownershipunit.TargetIdentity {
	t.Helper()
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, config)
	require.NoError(t, err)
	return identity
}

func TestCollector_TargetIdentity(t *testing.T) {
	target := func(network, address string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"network": network, "address": address}}
	}
	tests := map[string]struct {
		config    string
		want      ownershipunit.TargetIdentity
		wantLocal bool
	}{
		"default DSN": {
			config:    "name: local\n",
			wantLocal: true,
		},
		"default DSN written out": {
			config:    "dsn: 'root@tcp(localhost:3306)/'\n",
			wantLocal: true,
		},
		"loopback": {
			config:    "dsn: 'netdata@tcp(127.0.0.1:3306)/'\n",
			wantLocal: true,
		},
		"IPv6 loopback": {
			config:    "dsn: 'netdata@tcp([::1]:3306)/'\n",
			wantLocal: true,
		},
		"tcp with credentials and database": {
			config: "dsn: 'netdata:sentinel-password@tcp(192.0.2.20:3306)/app?tls=skip-verify'\n",
			want:   target("tcp", "192.0.2.20:3306"),
		},
		"tcp without a port": {
			config: "dsn: 'netdata@tcp(192.0.2.20)/'\n",
			want:   target("tcp", "192.0.2.20:3306"),
		},
		"unix socket": {
			config:    "dsn: 'netdata@unix(/var/run/mysqld/mysqld.sock)/'\n",
			wantLocal: true,
		},
		// The driver cannot split the reference from the port and adds the
		// default port; the result is still equal on every Agent.
		"secret reference in the address, as written": {
			config: "dsn: 'netdata:${env:DB_PASSWORD}@tcp(${env:DB_HOST}:3306)/'\n",
			want:   target("tcp", "[${env:DB_HOST}:3306]:3306"),
		},
		"whole DSN as a secret reference falls back to the job name": {
			config: "dsn: '${store:vault:mysql:dsn}'\n",
		},
		"my.cnf falls back to the job name": {
			config: "my.cnf: /etc/my.cnf\n",
		},
		"no DSN falls back to the job name": {
			config: "dsn: ''\n",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			if test.wantLocal {
				_, err := ownershipunittest.FromYAML(t, New().TargetIdentity, test.config)
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			assert.Equal(t, test.want, mysqlTargetIdentity(t, test.config))
		})
	}
}

// User, password, database and parameters do not identify the server; its
// network and address do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline := mysqlTargetIdentity(t, "dsn: 'netdata@tcp(192.0.2.20:3306)/'\n")

	same := map[string]string{
		"user and password": "dsn: 'monitor:sentinel-password@tcp(192.0.2.20:3306)/'\n",
		// A time zone parameter is not read: parsing it would read zone files.
		"time zone":         "dsn: 'netdata@tcp(192.0.2.20:3306)/?loc=Nowhere%2FZone'\n",
		"bad parameters":    "dsn: 'netdata@tcp(192.0.2.20:3306)/?parseTime=maybe'\n",
		"database":          "dsn: 'netdata@tcp(192.0.2.20:3306)/app'\n",
		"parameters":        "dsn: 'netdata@tcp(192.0.2.20:3306)/?timeout=5s&tls=true'\n",
		"default port":      "dsn: 'netdata@tcp(192.0.2.20)/'\n",
		"collector options": "dsn: 'netdata@tcp(192.0.2.20:3306)/'\nupdate_every: 10\ntimeout: 3\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			assert.Equal(t, baseline, mysqlTargetIdentity(t, config))
		})
	}

	different := map[string]string{
		"address": "dsn: 'netdata@tcp(192.0.2.21:3306)/'\n",
		"port":    "dsn: 'netdata@tcp(192.0.2.20:3307)/'\n",
		"network": "dsn: 'netdata@tcp6(192.0.2.20:3306)/'\n",
	}
	for name, config := range different {
		t.Run("different/"+name, func(t *testing.T) {
			assert.NotEqual(t, baseline, mysqlTargetIdentity(t, config))
		})
	}
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	tests := map[string]struct {
		config string
		want   string
	}{
		"target": {
			config: "dsn: 'netdata:sentinel-password@tcp(192.0.2.20:3306)/app'\n",
			want:   "target:go.d:mysql:289abeac1dacd865f837c22b45bcb807",
		},
		"job name fallback": {
			config: "my.cnf: /etc/my.cnf\n",
			want:   "job:go.d:mysql:primary",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			identity := mysqlTargetIdentity(t, test.config)
			unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
				Plugin: "go.d",
				Module: "mysql",
				Name:   "primary",
				Option: &ownershipunit.Option{Enabled: new(true)},
			}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
			require.NoError(t, err)
			require.True(t, shared)

			assert.Equal(t, test.want, unit.ID)
			assert.NotContains(t, unit.ID, "192.0.2.20")
			assert.NotContains(t, unit.ID, "sentinel")
		})
	}
}

// The declaration decodes only keys of the collector's configuration.
func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "dsn: 'netdata@tcp(192.0.2.20:3306)/'\ntimeout: 3\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity, `{"dsn": "netdata@tcp(192.0.2.20:3306)/", "timeout": 3}`)
	require.NoError(t, err)

	assert.Equal(t, fromYAML, fromJSON)
}
