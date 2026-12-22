// SPDX-License-Identifier: GPL-3.0-or-later

package mongodb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func mongoIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"one host": {
			config: "uri: mongodb://netdata:sentinel-a@192.0.2.10:27018/admin\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27018"},
		},
		"one host, default port": {
			config: "uri: mongodb://192.0.2.10\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		// A reference is one value: the '/' of its path is not the
		// unescaped slash the driver rejects in user information.
		"password a file reference": {
			config: "uri: 'mongodb://netdata:${file+urienc:/run/secrets/mongodb}@192.0.2.10:27018/admin'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27018"},
		},
		"password a command reference with '@'": {
			config: "uri: 'mongodb://netdata:${cmd:/usr/bin/get-secret db@vault}@192.0.2.10/admin'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		"password a file reference, localhost": {
			config:    "uri: 'mongodb://netdata:${file+urienc:/run/secrets/mongodb}@localhost/admin'\n",
			wantLocal: true,
		},
		// A reference in an option is one value: its ';', '&' and '=' split
		// nothing, and its '%' is not unescaped.
		"option a command reference with ';', '&' and '='": {
			config: "uri: 'mongodb://192.0.2.10:27018/admin?authSource=${cmd:/usr/bin/get-db a;b&c=d}&tls=true'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27018"},
		},
		"option a file reference with '%'": {
			config: "uri: 'mongodb://192.0.2.10/admin?tlsCAFile=${file:/run/ca%1.pem}'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		// Only an SRV URI accepts srvServiceName, and no other option moves the hosts.
		"option key a reference": {
			config: "uri: 'mongodb://192.0.2.10:27017/admin?${env:MONGO_OPTION}=x'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		"option key a reference, localhost": {
			config:    "uri: 'mongodb://localhost:27017/admin?${env:MONGO_OPTION}=x'\n",
			wantLocal: true,
		},
		"database a file reference with '?'": {
			config: "uri: 'mongodb://192.0.2.10/${file:/run/db?name}'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		"seed list": {
			config: "uri: mongodb://netdata:sentinel-a@192.0.2.11:27017,192.0.2.10/admin?replicaSet=rs0\n",
			want:   map[string]string{"hosts": "192.0.2.10:27017,192.0.2.11:27017"},
		},
		"seed list repeats a host": {
			config: "uri: mongodb://192.0.2.10,192.0.2.10:27017\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		"IPv6 seed list": {
			config: "uri: mongodb://[2001:DB8::2],[2001:db8::1]:27018\n",
			want:   map[string]string{"hosts": "[2001:db8::1]:27018,[2001:db8::2]:27017"},
		},
		// The driver ends user information at the first '@' and rejects a
		// second one.
		"unescaped @ in the password": {config: "uri: 'mongodb://netdata:p@ss@192.0.2.10/'\n"},
		"? in the password": {
			config: "uri: 'mongodb://netdata:1234?5@192.0.2.10:27017/'\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "27017"},
		},
		"@ in the options":       {config: "uri: 'mongodb://192.0.2.10:27017/?authSource=a@b'\n"},
		"options without a path": {config: "uri: 'mongodb://192.0.2.10?replicaSet=rs0'\n"},
		"escaped host": {
			config: "uri: 'mongodb://Target%2EExample:27018/'\n",
			want:   map[string]string{"host": "target.example", "port": "27018"},
		},
		"srv": {
			config: "uri: mongodb+srv://netdata:sentinel-a@Cluster0.Target.Example/?tls=true\n",
			want:   map[string]string{"srv": "cluster0.target.example"},
		},
		"srv, default service name": {
			config: "uri: mongodb+srv://Cluster0.Target.Example/?srvServiceName=MongoDB\n",
			want:   map[string]string{"srv": "cluster0.target.example"},
		},
		"srv, custom service name": {
			config: "uri: mongodb+srv://Cluster0.Target.Example/?tls=true&SRVSERVICENAME=Custom\n",
			want:   map[string]string{"srv": "cluster0.target.example", "srv_service": "custom"},
		},
		// A referenced name is kept as written: its length and case are
		// known only once it resolves.
		"srv, service name a reference": {
			config: "uri: 'mongodb+srv://cluster0.target.example/?srvServiceName=${cmd:/usr/bin/get-mongodb-service-name --cluster cluster0 --region eu}'\n",
			want: map[string]string{
				"srv":         "cluster0.target.example",
				"srv_service": "${cmd:/usr/bin/get-mongodb-service-name --cluster cluster0 --region eu}",
			},
		},
		"srv, option key a reference": {
			config: "uri: 'mongodb+srv://cluster0.target.example/?${env:MONGO_OPTION}=custom'\n",
		},
		"srv, the last service name wins": {
			config: "uri: mongodb+srv://cluster0.target.example/db?srvServiceName=a;srvServiceName=b\n",
			want:   map[string]string{"srv": "cluster0.target.example", "srv_service": "b"},
		},
		"srv, empty service name":  {config: "uri: mongodb+srv://cluster0.target.example/?srvServiceName=\n"},
		"srv, option without =":    {config: "uri: mongodb+srv://cluster0.target.example/?tls\n"},
		"service name without srv": {config: "uri: mongodb://192.0.2.10/?srvServiceName=custom\n"},
		"default URI":              {config: "{}\n", wantLocal: true},
		"local member":             {config: "uri: mongodb://192.0.2.10,localhost\n", wantLocal: true},
		"socket":                   {config: "uri: mongodb://%2Ftmp%2Fmongodb-27017.sock\n", wantLocal: true},
		"host a reference":         {config: "uri: mongodb://${env:MONGO_HOST}:27017\n"},
		"whole URI a reference":    {config: "uri: '${store:vault:mongodb:uri}'\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := mongoIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials, the database, options and the order of the seed list do not identify the deployment.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := mongoIdentity(
		t,
		"uri: mongodb://netdata:sentinel-a@192.0.2.11:27017,192.0.2.10/admin?replicaSet=rs0\n",
	)
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"credentials":            "uri: mongodb://monitor:sentinel-b@192.0.2.11:27017,192.0.2.10/admin?replicaSet=rs0\n",
		"order and default port": "uri: mongodb://192.0.2.10:27017,192.0.2.11\n",
		"database and options":   "uri: mongodb://192.0.2.10,192.0.2.11/app?tls=true\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := mongoIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"member":        "uri: mongodb://192.0.2.10,192.0.2.12\n",
		"fewer members": "uri: mongodb://192.0.2.10\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := mongoIdentity(t, config)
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
		"uri: mongodb://netdata:sentinel-a@192.0.2.11:27017,192.0.2.10/admin?replicaSet=rs0\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"uri": "mongodb://netdata:sentinel-a@192.0.2.11:27017,192.0.2.10/admin?replicaSet=rs0"}`,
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
		"uri: mongodb://netdata:sentinel-a@192.0.2.11:27017,192.0.2.10/admin?replicaSet=rs0\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "mongodb",
		Name:   "job",
		Option: &ownershipunit.Option{
			Enabled: new(true),
		},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:mongodb:9c66c6e75624a0c1fc3282bb9a9f17bb", unit.ID)
}
