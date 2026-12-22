// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit"
	"github.com/netdata/netdata/go/plugins/plugin/framework/ownershipunit/ownershipunittest"
)

var _ collectorapi.TargetIdentifier = (*Collector)(nil)

func whoisqueryIdentity(t *testing.T, config string) (map[string]string, error) {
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
		"domain": {
			config: "source: target.example\n",
			want:   map[string]string{"domain": "target.example"},
		},
		"any case, trailing dot": {
			config: "source: ' Target.Example. '\n",
			want:   map[string]string{"domain": "target.example"},
		},
		"reference": {config: "source: ${env:DOMAIN}\n"},
		"no source": {config: "{}\n"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := whoisqueryIdentity(t, test.config)
			if test.wantLocal {
				require.ErrorIs(t, err, ownershipunit.ErrLocalTarget)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

// The thresholds are what a job reports, not what it queries.
func TestCollector_TargetIdentityInputs(t *testing.T) {
	baseline, err := whoisqueryIdentity(t, "source: target.example\n")
	require.NoError(t, err)
	require.NotEmpty(t, baseline)
	for name, config := range map[string]string{
		"thresholds": "source: target.example\ndays_until_expiration_warning: 10\n",
	} {
		t.Run("same/"+name, func(t *testing.T) {
			got, err := whoisqueryIdentity(t, config)
			require.NoError(t, err)
			assert.Equal(t, baseline, got)
		})
	}
	for name, config := range map[string]string{
		"domain": "source: other.example\n",
	} {
		t.Run("different/"+name, func(t *testing.T) {
			got, err := whoisqueryIdentity(t, config)
			require.NoError(t, err)
			assert.NotEqual(t, baseline, got)
		})
	}
}

// A job file and the same job submitted as JSON through DynCfg declare one
// target.
func TestCollector_TargetIdentitySources(t *testing.T) {
	fromYAML, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "source: target.example\n")
	require.NoError(t, err)
	fromJSON, err := ownershipunittest.FromJSON(t, New().TargetIdentity, `{"source": "target.example"}`)
	require.NoError(t, err)
	assert.Equal(t, fromYAML, fromJSON)
}

func TestCollector_TargetIdentityDecodedKeys(t *testing.T) {
	ownershipunittest.AssertDecodedKeys(t, New().TargetIdentity, Config{})
}

func TestCollector_TargetIdentityUnit(t *testing.T) {
	identity, err := ownershipunittest.FromYAML(t, New().TargetIdentity, "source: target.example\n")
	require.NoError(t, err)
	unit, shared, err := ownershipunit.Resolve(ownershipunit.Job{
		Plugin: "go.d",
		Module: "whoisquery",
		Name:   "job",
		Option: &ownershipunit.Option{Enabled: new(true)},
	}, func() (ownershipunit.TargetIdentity, error) { return identity, nil })
	require.NoError(t, err)
	require.True(t, shared)
	assert.Equal(t, "target:go.d:whoisquery:63efec03e48c748f9429df3ed32a7527", unit.ID)
}
