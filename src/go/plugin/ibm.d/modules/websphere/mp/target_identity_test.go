// SPDX-License-Identifier: GPL-3.0-or-later

//go:build cgo

package mp

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func TestCollector_TargetIdentity(t *testing.T) {
	ownershipunittest.AssertURLTarget(t, ownershipunittest.Endpoint{
		New:         func() ownershipunittest.Declare { return New().TargetIdentity },
		Config:      Config{},
		Key:         "url",
		Scheme:      "https",
		DefaultPort: 443,
		Default:     New().Config.URL,
		Credentials: []string{"username", "password", "proxy_username", "proxy_password", "bearer_token_file"},
		Unit:        "target:ibm.d:websphere_mp:a4c673b33123a8a6f74ec11c20ccb1f1",
	})
}

// An absolute metrics_endpoint replaces url, as Init does; a relative one
// keeps the url's server.
func TestCollector_TargetIdentityMetricsEndpoint(t *testing.T) {
	target := func(host, port string) ownershipunit.TargetIdentity {
		return ownershipunit.TargetIdentity{Input: map[string]string{"host": host, "port": port}}
	}
	tests := map[string]struct {
		config    string
		want      ownershipunit.TargetIdentity
		wantLocal bool
	}{
		"relative endpoint": {
			config: "url: https://192.0.2.10:9443\nmetrics_endpoint: /metrics/base\n",
			want:   target("192.0.2.10", "9443"),
		},
		"empty endpoint": {
			config: "url: https://192.0.2.10:9443\nmetrics_endpoint: ''\n",
			want:   target("192.0.2.10", "9443"),
		},
		"absolute endpoint replaces url": {
			config: "url: https://192.0.2.10:9443\nmetrics_endpoint: http://192.0.2.11:9080/metrics\n",
			want:   target("192.0.2.11", "9080"),
		},
		"absolute endpoint with the default url": {
			config: "metrics_endpoint: ' https://Liberty.Example/metrics'\n",
			want:   target("liberty.example", "443"),
		},
		"absolute local endpoint": {
			config:    "url: https://192.0.2.10:9443\nmetrics_endpoint: http://127.0.0.1:9080/metrics\n",
			wantLocal: true,
		},
		"default url": {
			config:    "{}\n",
			wantLocal: true,
		},
		"endpoint as a reference": {
			config: "url: https://192.0.2.10:9443\nmetrics_endpoint: ${env:METRICS_URL}\n",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := ownershipunittest.FromYAML(t, New().TargetIdentity, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_TargetIdentityMetricsEndpointSources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity,
		"url: https://192.0.2.10:9443\nmetrics_endpoint: http://192.0.2.11:9080/metrics\npassword: sentinel\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity,
		`{"url": "https://192.0.2.10:9443", "metrics_endpoint": "http://192.0.2.11:9080/metrics", "password": "sentinel"}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}
