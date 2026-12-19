// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func oracledbIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"service": {
			config: "dsn: oracle://netdata:sentinel-a@192.0.2.10:1521/ORCLPDB1\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "service": "orclpdb1"},
		},
		"service name parameter": {
			config: "dsn: 'oracle://netdata@192.0.2.10:1521/?SERVICE NAME=XE'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "service": "xe"},
		},
		"host name": {
			config: "dsn: oracle://netdata@DB.Example.:1521/xe\n",
			want:   map[string]string{"host": "db.example", "port": "1521", "service": "xe"},
		},
		// go-ora sends the SID instead of the service name when one is set.
		"sid": {
			config: "dsn: 'oracle://netdata@192.0.2.10:1521/?SID=ORCL'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "sid": "ORCL"},
		},
		"sid wins over the service name": {
			config: "dsn: 'oracle://netdata@192.0.2.10:1521/xe?sid=ORCL'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "sid": "ORCL"},
		},
		// go-ora dials 1521 when the port is empty.
		"empty port": {
			config: "dsn: oracle://netdata@192.0.2.10:/xe\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "service": "xe"},
		},
		"unix socket": {
			config:    "dsn: 'oracle://netdata@192.0.2.10:1521/xe?UNIX SOCKET=/run/oracle/listener.sock'\n",
			wantLocal: true,
		},
		"unix socket, any key case": {
			config:    "dsn: 'oracle://netdata@192.0.2.10:1521/xe?unix socket=/run/oracle/listener.sock'\n",
			wantLocal: true,
		},
		"localhost": {config: "dsn: oracle://netdata@localhost:1521/xe\n", wantLocal: true},
		"password a reference": {
			config: "dsn: 'oracle://netdata:${env+urienc:ORACLE_PASSWORD}@192.0.2.10:1521/XE'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "service": "xe"},
		},
		"password a store reference, sid": {
			config: "dsn: 'oracle://netdata:${store+urienc:vault:prod:secret/ora#pw}@192.0.2.10:1521/?SID=ORCL'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "sid": "ORCL"},
		},
		"password a reference, localhost": {
			config:    "dsn: 'oracle://netdata:${env+urienc:ORACLE_PASSWORD}@localhost:1521/xe'\n",
			wantLocal: true,
		},
		"unix socket and a connect descriptor": {
			config:    "dsn: 'oracle://netdata@192.0.2.10:1521/xe?connStr=(DESCRIPTION=(ADDRESS=(HOST=192.0.2.11)))&unix socket=/run/oracle/listener.sock'\n",
			wantLocal: true,
		},
		"unix socket and a query key a reference": {
			config:    "dsn: 'oracle://netdata@192.0.2.10:1521/xe?${env:ORACLE_KEY}=x&unix socket=/run/oracle/listener.sock'\n",
			wantLocal: true,
		},
		"query a store reference, then a sid": {
			config: "dsn: 'oracle://netdata@192.0.2.10:1521/xe?wallet password=${store:vault:prod:secret/ora#wallet}&SID=ORCL'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "sid": "ORCL"},
		},
		"query key a reference": {
			config: "dsn: 'oracle://netdata@192.0.2.10:1521/xe?${env:ORACLE_KEY}=x'\n",
		},
		// A port written as a reference does not parse: only a local host is known.
		"port a reference, localhost": {
			config:    "dsn: 'oracle://netdata@localhost:${env:ORACLE_PORT}/xe'\n",
			wantLocal: true,
		},
		"port a reference": {
			config: "dsn: 'oracle://netdata@192.0.2.10:${env:ORACLE_PORT}/xe'\n",
		},
		"port a reference, localhost, a connect descriptor": {
			config: "dsn: 'oracle://netdata@localhost:${env:ORACLE_PORT}/xe?connStr=(DESCRIPTION=(ADDRESS=(HOST=192.0.2.10)))'\n",
		},
		"port a reference, localhost, a query key a reference": {
			config: "dsn: 'oracle://netdata@localhost:${env:ORACLE_PORT}/xe?${env:ORACLE_KEY}=x'\n",
		},
		"port a reference, unix socket": {
			config:    "dsn: 'oracle://netdata@192.0.2.10:${env:ORACLE_PORT}/xe?unix socket=/run/oracle/listener.sock'\n",
			wantLocal: true,
		},
		"port a reference, unix socket in the fragment": {
			config: "dsn: 'oracle://netdata@192.0.2.10:${env:ORACLE_PORT}/xe#?unix socket=/run/oracle/listener.sock'\n",
		},
		"service a reference": {
			config: "dsn: 'oracle://netdata@192.0.2.10:1521/${env:ORACLE_SERVICE}'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "1521", "service": "${env:ORACLE_SERVICE}"},
		},
		"connect descriptor": {
			config: "dsn: 'oracle://netdata@:0/?connStr=(DESCRIPTION=(ADDRESS=(HOST=192.0.2.10)(PORT=1521)))'\n",
		},
		"server list":           {config: "dsn: 'oracle://netdata@192.0.2.10:1521/xe?server=192.0.2.11:1521'\n"},
		"whole DSN a reference": {config: "dsn: '${store:vault:oracle:dsn}'\n"},
		"no DSN":                {config: "{}\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := oracledbIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials and parameters do not identify the database; the listener and the service do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := oracledbIdentity(t, "dsn: oracle://netdata:sentinel-a@192.0.2.10:1521/ORCLPDB1\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"credentials": "dsn: oracle://monitor:sentinel-b@192.0.2.10:1521/ORCLPDB1\n",
		"parameters":  "dsn: oracle://netdata@192.0.2.10:1521/orclpdb1?TIMEOUT=10\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := oracledbIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"host":    "dsn: oracle://netdata@192.0.2.11:1521/ORCLPDB1\n",
		"port":    "dsn: oracle://netdata@192.0.2.10:1522/ORCLPDB1\n",
		"sid":     "dsn: 'oracle://netdata@192.0.2.10:1521/?SID=ORCLPDB1'\n",
		"service": "dsn: oracle://netdata@192.0.2.10:1521/ORCLPDB2\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := oracledbIdentity(t, config)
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
		"dsn: oracle://netdata:sentinel-a@192.0.2.10:1521/ORCLPDB1\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"dsn": "oracle://netdata:sentinel-a@192.0.2.10:1521/ORCLPDB1"}`,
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
		"dsn: oracle://netdata:sentinel-a@192.0.2.10:1521/ORCLPDB1\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "oracledb",
		Name:   "job",
		Option: &ownershipunit.Option{
			Enabled: new(true),
		},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:oracledb:4dc84b3426b21931f43161824a7bfc27", unit.ID)
}
