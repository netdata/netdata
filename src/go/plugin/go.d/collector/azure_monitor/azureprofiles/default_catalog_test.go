// SPDX-License-Identifier: GPL-3.0-or-later

package azureprofiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadFromDefaultDirs_LoadsAllStockProfiles(t *testing.T) {
	dir := azureProfilesDirFromThisFile()
	require.NotEmpty(t, dir)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	var want int
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}
		want++
	}

	catalog, err := LoadFromDefaultDirs()
	require.NoError(t, err)

	assert.Equal(t, want, catalog.Len())
}

func TestLoadFromDefaultDirs_StockProfilesUseSelectorShorthand(t *testing.T) {
	dir := azureProfilesDirFromThisFile()
	require.NotEmpty(t, dir)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		ext := strings.ToLower(filepath.Ext(name))
		if ext != ".yaml" && ext != ".yml" {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)

		for line := range strings.SplitSeq(string(data), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "- selector:") {
				continue
			}

			selector := strings.TrimSpace(strings.TrimPrefix(line, "- selector:"))
			if selector == "" || strings.HasPrefix(selector, "{") {
				continue
			}

			assert.Falsef(t, strings.HasPrefix(selector, strings.TrimSuffix(name, ext)+"."), "stock profile %q should use selector shorthand, found %q", name, selector)
		}
	}
}

func TestLoadFromDefaultDirs_StockProfilesPromoteDocumentedResourceLabels(t *testing.T) {
	catalog, err := LoadFromDefaultDirs()
	require.NoError(t, err)

	documented := []string{"resource_name", "resource_group", "region", "resource_type", "profile", "subscription_id"}
	for _, entry := range catalog.Sorted() {
		defaults := entry.Profile.Template.ChartDefaults
		require.NotNilf(t, defaults, "stock profile %q has no chart_defaults", entry.Name)
		for _, label := range documented {
			assert.Containsf(t, defaults.LabelPromoted, label, "stock profile %q does not promote %q", entry.Name, label)
		}
	}
}

func TestLoadFromDefaultDirs_StockFileSharesRequireExplicitSelection(t *testing.T) {
	catalog, err := LoadFromDefaultDirs()
	require.NoError(t, err)
	assert.Equal(t, []string{"storage_accounts"}, catalog.ProfilesForResourceTypes(map[string]struct{}{
		"microsoft.storage/storageaccounts": {},
	}))
	profile, ok := catalog.Get("storage_file_shares")
	require.True(t, ok)
	assert.Equal(t, "explicit", profile.Selection)
	assert.Equal(t, "azure_file_shares", profile.Reader)
	assert.Empty(t, profile.Metrics)
	assert.Equal(t, []string{"resource_uid", "file_share"}, profile.Template.ChartDefaults.Instances.ByLabels)
	assert.Equal(t, "storage_file_shares", profile.Template.ContextNamespace)
	require.Len(t, profile.Template.Charts, 2)
	chart := profile.Template.Charts[0]
	assert.Equal(t, "free_capacity", chart.Context)
	assert.Equal(t, "Azure File Share Free Capacity", chart.Title)
	assert.Equal(t, "bytes", chart.Units)
	require.Len(t, chart.Dimensions, 1)
	assert.Equal(t, "free", chart.Dimensions[0].Name)
	assert.Equal(t, "storage_file_shares.free_capacity_bytes", chart.Dimensions[0].Selector)

	capacity := profile.Template.Charts[1]
	assert.Equal(t, "capacity", capacity.Context)
	assert.Equal(t, "Azure File Share Capacity", capacity.Title)
	assert.Equal(t, "bytes", capacity.Units)
	require.Len(t, capacity.Dimensions, 2)
	assert.Equal(t, "used", capacity.Dimensions[0].Name)
	assert.Equal(t, "quota", capacity.Dimensions[1].Name)
}

// Catalog caching (load-once, retry-after-failure, disabled-under-test) is now
// provided and tested by pkg/profilecatalog (Cached); it is not re-tested per
// collector.
