// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package jmx

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func jmxIdentity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	return ownershipunittest.FromYAML(t, New().TargetIdentity, config)
}

func TestCollector_TargetIdentity(t *testing.T) {
	target := func(host, port string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"host": host, "port": port}}
	}
	tests := map[string]struct {
		jmxURL    string
		want      ownershipunit.TargetIdentity
		wantLocal bool
	}{
		"rmi registry": {
			jmxURL: "service:jmx:rmi:///jndi/rmi://192.0.2.10:9999/jmxrmi",
			want:   target("192.0.2.10", "9999"),
		},
		"rmi registry without a port": {
			jmxURL: "service:jmx:rmi:///jndi/rmi://192.0.2.10/jmxrmi",
			want:   target("192.0.2.10", "1099"),
		},
		"rmi registry wins over the export address": {
			jmxURL: "service:jmx:rmi://192.0.2.11:9998/jndi/rmi://192.0.2.10:9999/jmxrmi",
			want:   target("192.0.2.10", "9999"),
		},
		"iiop naming service": {
			jmxURL: "service:jmx:iiop://192.0.2.10:2809/jndi/JMXConnector",
			want:   target("192.0.2.10", "2809"),
		},
		"rest connector": {
			jmxURL: "service:jmx:rest://192.0.2.10:9443/IBMJMXConnectorREST",
			want:   target("192.0.2.10", "9443"),
		},
		"service URL without a port": {
			jmxURL: "service:jmx:iiop://192.0.2.10/jndi/JMXConnector",
			want:   target("192.0.2.10", ""),
		},
		"prefix and protocol case, spaces and host spelling": {
			jmxURL: " SERVICE:JMX:IIOP://WAS.Example.:2809/jndi/JMXConnector ",
			want:   target("was.example", "2809"),
		},
		"IPv6 host": {
			jmxURL: "service:jmx:rmi:///jndi/rmi://[2001:DB8::1]:9999/jmxrmi",
			want:   target("2001:db8::1", "9999"),
		},
		"local rmi registry":           {jmxURL: "service:jmx:rmi:///jndi/rmi://localhost:9999/jmxrmi", wantLocal: true},
		"rmi registry without a host":  {jmxURL: "service:jmx:rmi:///jndi/rmi:///jmxrmi", wantLocal: true},
		"rmi registry with only port":  {jmxURL: "service:jmx:rmi:///jndi/rmi://:9999/jmxrmi", wantLocal: true},
		"local iiop naming service":    {jmxURL: "service:jmx:iiop://127.0.0.1:2809/jndi/JMXConnector", wantLocal: true},
		"local rest connector":         {jmxURL: "service:jmx:rest://[::1]:9443/IBMJMXConnectorREST", wantLocal: true},
		"encoded rmi stub":             {jmxURL: "service:jmx:rmi://192.0.2.10/stub/rO0ABXNy"},
		"encoded iiop IOR":             {jmxURL: "service:jmx:iiop://192.0.2.10/ior/IOR:000000000000003b"},
		"jndi name without a host":     {jmxURL: "service:jmx:rmi:///jndi/jmxrmi"},
		"opaque jndi URL":              {jmxURL: "service:jmx:iiop:///jndi/corbaname:iiop:192.0.2.10:2809#JMXConnector"},
		"not a JMX service URL":        {jmxURL: "rmi://192.0.2.10:9999/jmxrmi"},
		"no jmx_url":                   {jmxURL: ""},
		"secret reference":             {jmxURL: "${env:JMX_URL}"},
		"secret reference in the host": {jmxURL: "service:jmx:rmi:///jndi/rmi://${env:JMX_HOST}:9999/jmxrmi"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := jmxIdentity(t, "jmx_url: '"+test.jmxURL+"'\n")
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// Credentials, the helper and labels do not identify the server; the host and
// port the client contacts do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	const base = "jmx_url: service:jmx:rmi:///jndi/rmi://192.0.2.10:9999/jmxrmi\n"
	baseline, err := jmxIdentity(t, base)
	require.NoError(t, err)

	same := map[string]string{
		"credentials": base + "jmx_username: sentinel-user\njmx_password: sentinel-password\n",
		"helper":      base + "jmx_classpath: /opt/example/lib\njava_exec_path: /usr/bin/java\njmx_timeout: 10s\n",
		"labels":      base + "cell_name: cell01\nnode_name: node01\nserver_name: server1\n",
		"jndi name":   "jmx_url: service:jmx:rmi:///jndi/rmi://192.0.2.10:9999/other\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := jmxIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	different := map[string]string{
		"host": "jmx_url: service:jmx:rmi:///jndi/rmi://192.0.2.11:9999/jmxrmi\n",
		"port": "jmx_url: service:jmx:rmi:///jndi/rmi://192.0.2.10:9998/jmxrmi\n",
	}
	for name, config := range different {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := jmxIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
		"jmx_url: service:jmx:iiop://192.0.2.10:2809/jndi/JMXConnector\njmx_password: sentinel\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity,
		`{"jmx_url": "service:jmx:iiop://192.0.2.10:2809/jndi/JMXConnector", "jmx_password": "sentinel"}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := jmxIdentity(t, "jmx_url: service:jmx:rmi:///jndi/rmi://192.0.2.10:8080/jmxrmi\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "ibm.d",
		Module: "websphere_jmx",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:ibm.d:websphere_jmx:a4c673b33123a8a6f74ec11c20ccb1f1", unit.ID)
}
