// SPDX-License-Identifier: GPL-3.0-or-later

package azureprofiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

const fileShareProfileYAML = `
display_name: Account Shares
resource_type: Microsoft.Storage/storageAccounts
selection: explicit
reader: azure_file_shares
template:
  family: Account Shares
  context_namespace: custom_shares
  charts:
    - id: custom_share_capacity
      title: Free Capacity
      context: free_capacity
      units: bytes
      dimensions:
        - selector: free_capacity_bytes{region="eastus"}
          name: free
    - id: custom_capacity
      title: Share Capacity
      context: capacity
      units: bytes
      dimensions:
        - selector: file_share.capacity_used_bytes
          name: used
        - selector: file_share.capacity_quota_bytes
          name: quota
`

func TestCatalog_ProfileSelectionAndReaderBasename(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string]string{
		"existing_auto": resourceProfileYAML,
		"declared_auto": resourceProfileYAML + "\nselection: auto\n",
		"explicit_vm":   resourceProfileYAML + "\nselection: explicit\n",
		"custom_shares": fileShareProfileYAML,
		"scoped_shares": fileShareProfileYAML + `
resource_labels:
  - name: account_kind
    property: properties.secondaryStatus
`,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(data), 0o644))
	}
	catalog, err := LoadFromDirs([]DirSpec{{Path: dir, IsStock: true}})
	require.NoError(t, err)
	wantAuto := []string{"declared_auto", "existing_auto"}
	assert.Equal(t, wantAuto, catalog.AutoProfileNames())
	assert.Equal(t, wantAuto, catalog.ProfilesForResourceTypes(map[string]struct{}{
		"microsoft.compute/virtualmachines": {},
		"microsoft.storage/storageaccounts": {},
	}))
	resolved, err := catalog.Resolve([]string{"custom_shares", "scoped_shares"})
	require.NoError(t, err)
	for _, p := range resolved {
		assert.Equal(t, "azure_file_shares", p.Config.Reader)
		assert.Equal(t, "explicit", p.Config.Selection)
		assert.Empty(t, p.Config.Metrics)
		capacity := p.Config.Template.Charts[1].Dimensions
		assert.Equal(t, p.Name+".file_share.capacity_used_bytes", capacity[0].Selector)
		assert.Equal(t, p.Name+".file_share.capacity_quota_bytes", capacity[1].Selector)
		assert.Equal(t, p.Name+`.free_capacity_bytes{region="eastus"}`, p.Config.Template.Charts[0].Dimensions[0].Selector)
	}
	assert.Equal(t, "custom_shares.free_capacity", FileShareCapacityInstrument("custom_shares"))
	assert.Equal(t, "custom_shares.free_capacity_bytes", FileShareCapacityMetric("custom_shares"))
	assert.Empty(t, DiscoveryScopeFor(resolved[:1]).Properties)
	scope := DiscoveryScopeFor(resolved)
	assert.Equal(t, []string{"Microsoft.Storage/storageAccounts"}, scope.ResourceTypes)
	assert.Equal(t, []string{"properties.secondaryStatus"}, scope.Properties)
}

func TestProfile_FileShareReaderValidation(t *testing.T) {
	for _, tc := range []struct {
		name    string
		from    string
		to      string
		wantErr string
	}{
		{"unknown selection", "selection: explicit", "selection: maybe", "'selection' must be one of"},
		{"unknown reader", "reader: azure_file_shares", "reader: synthetic_unknown_reader", `unsupported reader, expected "azure_file_shares"`},
		{"wrong resource type", "Microsoft.Storage/storageAccounts", "Microsoft.Web/sites", "requires resource_type"},
		{"missing explicit selection", "selection: explicit", "", "requires 'selection: explicit'"},
		{"request auto selection", "selection: explicit", "selection: auto", "requires 'selection: explicit'"},
		{"no reader or metrics", "reader: azure_file_shares", "", "'metrics' must contain at least one metric"},
		{"unknown selector", "free_capacity_bytes{", "free_capacity{", `metric "free_capacity" is not visible`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := strings.Replace(fileShareProfileYAML, tc.from, tc.to, 1)
			var p Profile
			require.NoError(t, yaml.Unmarshal([]byte(data), &p))
			require.NoError(t, p.Normalize("custom_shares"))
			err := p.Validate("custom_shares", "custom_shares")
			require.ErrorContains(t, err, tc.wantErr)
			assert.NotContains(t, err.Error(), "synthetic_unknown_reader")
		})
	}

	for _, id := range []string{"free_capacity", "free_capacity_bytes"} {
		t.Run("with resource state "+id, func(t *testing.T) {
			var p Profile
			require.NoError(t, yaml.Unmarshal([]byte(fileShareProfileYAML), &p))
			p.ResourceStates = []ResourceState{{
				ID:       id,
				Property: "properties.statusOfPrimary",
				States:   []StateOption{{Name: "available", Value: "available"}},
			}}
			require.NoError(t, p.Normalize("custom_shares"))
			require.ErrorContains(t, p.Validate("custom_shares", "custom_shares"), "collides with a metric series")
		})
	}
}

func TestProfile_FileShareReaderCanCoexistWithMetricsAndStates(t *testing.T) {
	var p Profile
	require.NoError(t, yaml.Unmarshal([]byte(fileShareProfileYAML+`
metrics:
  - id: availability
    azure_name: Availability
    series:
      - aggregation: average
        kind: gauge
resource_states:
  - id: capacity
    property: properties.statusOfPrimary
    states:
      - name: available
        value: available
`), &p))
	require.NoError(t, p.Normalize("custom_shares"))
	require.NoError(t, p.Validate("custom_shares", "custom_shares"))
	assert.Equal(t, []string{
		"custom_shares.availability_average",
		"custom_shares.capacity",
		"custom_shares.file_share.capacity_quota_bytes",
		"custom_shares.file_share.capacity_used_bytes",
		"custom_shares.free_capacity_bytes",
	}, p.VisibleMetrics("custom_shares"))
}
