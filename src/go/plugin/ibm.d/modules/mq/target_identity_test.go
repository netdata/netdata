// SPDX-License-Identifier: GPL-3.0-or-later

package mq

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func mqIdentity(t *testing.T, config string) (ownershipunit.TargetIdentity, error) {
	t.Helper()
	return ownershipunittest.FromYAML(t, New().TargetIdentity, config)
}

func TestCollector_TargetIdentity(t *testing.T) {
	target := func(host, port string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"host": host, "port": port}}
	}
	tests := map[string]struct {
		config    string
		want      ownershipunit.TargetIdentity
		wantLocal bool
	}{
		"host and port": {
			config: "host: 192.0.2.10\nport: 1415\n",
			want:   target("192.0.2.10", "1415"),
		},
		"default port": {
			config: "host: 192.0.2.10\n",
			want:   target("192.0.2.10", "1414"),
		},
		"IPv6 host": {
			config: "host: 2001:DB8::1\nport: 1414\n",
			want:   target("2001:db8::1", "1414"),
		},
		"host name": {
			config: "host: ' MQ.Example. '\n",
			want:   target("mq.example", "1414"),
		},
		"default host":         {config: "{}\n", wantLocal: true},
		"localhost":            {config: "host: localhost\nport: 1415\n", wantLocal: true},
		"loopback address":     {config: "host: 127.0.0.1\n", wantLocal: true},
		"host as a reference":  {config: "host: ${env:MQ_HOST}\n"},
		"port as a reference":  {config: "host: 192.0.2.10\nport: ${env:MQ_PORT}\n"},
		"connection name list": {config: "host: 192.0.2.10(1414),192.0.2.11\n"},
		"no host":              {config: "host: ''\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := mqIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The queue manager name, channel, credentials and collection options do not
// identify the listener; its host and port do.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	const base = "host: 192.0.2.10\nport: 1414\n"
	baseline, err := mqIdentity(t, base)
	require.NoError(t, err)

	same := map[string]string{
		"queue manager":   base + "queue_manager: QM2\n",
		"channel":         base + "channel: NETDATA.SVRCONN\n",
		"credentials":     base + "user: sentinel-user\npassword: sentinel-password\n",
		"collect options": base + "collect_queues: false\nmax_queues: 10\nupdate_every: 10\n",
	}
	for name, config := range same {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := mqIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}

	different := map[string]string{
		"host": "host: 192.0.2.11\nport: 1414\n",
		"port": "host: 192.0.2.10\nport: 1415\n",
	}
	for name, config := range different {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := mqIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
		"host: 192.0.2.10\nport: 1414\nqueue_manager: QM1\npassword: sentinel\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity,
		`{"host": "192.0.2.10", "port": 1414, "queue_manager": "QM1", "password": "sentinel"}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := mqIdentity(t, "host: 192.0.2.10\nport: 1414\npassword: sentinel\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "ibm.d",
		Module: "mq",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:ibm.d:mq:bbb3e802c446af7f1d382119e8bf20fe", unit.ID)
}
