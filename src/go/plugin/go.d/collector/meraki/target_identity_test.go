// SPDX-License-Identifier: GPL-3.0-or-later

package meraki

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func merakiIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"organization": {
			config: "url: https://192.0.2.10:8080/api\norganization_id: \"12345\"\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "8080", "organization_id": "12345"},
		},
		"default url": {
			config: "organization_id: \"12345\"\n",
			want:   map[string]string{"host": "api.meraki.com", "port": "443", "organization_id": "12345"},
		},
		"organization id trimmed": {
			config: "url: https://192.0.2.10:8080/api\norganization_id: \" 12345 \"\n",
			want:   map[string]string{"host": "192.0.2.10", "port": "8080", "organization_id": "12345"},
		},
		"organization id a reference": {config: "url: https://192.0.2.10:8080/api\norganization_id: ${env:ID}\n"},
		"no organization id":          {config: "url: https://192.0.2.10:8080/api\n"},
		"url a reference":             {config: "url: ${env:API_URL}\norganization_id: \"12345\"\n"},
		"local url": {
			config:    "url: http://127.0.0.1:8080\norganization_id: \"12345\"\n",
			wantLocal: true,
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := merakiIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The API key and the collection choices do not change the target.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := merakiIdentity(t, "url: https://192.0.2.10:8080/api\norganization_id: \"12345\"\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"api key": "url: https://192.0.2.10:8080/api\norganization_id: \"12345\"\napi_key: sentinel-b\n",
		"path":    "url: https://192.0.2.10:8080/other\norganization_id: \"12345\"\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := merakiIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"organization": "url: https://192.0.2.10:8080/api\norganization_id: \"12346\"\n",
		"host":         "url: https://192.0.2.11:8080/api\norganization_id: \"12345\"\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := merakiIdentity(t, config)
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
		"url: https://192.0.2.10:8080/api\norganization_id: \"12345\"\n",
	)
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(
		t,
		New().TargetIdentity,
		`{"url": "https://192.0.2.10:8080/api", "organization_id": "12345"}`,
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
		"url: https://192.0.2.10:8080/api\norganization_id: \"12345\"\n",
	)
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "meraki",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:meraki:afd431c2b6b39a151dff1253690dbb70", unit.ID)
}
