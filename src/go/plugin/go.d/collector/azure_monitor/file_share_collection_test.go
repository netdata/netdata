// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/monitor/query/azmetrics"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/collector/azure_monitor/azureprofiles"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	storageAccountType       = azureprofiles.StorageAccountType
	storageAccountsProfile   = "storage_accounts"
	fileSharesProfile        = "storage_file_shares"
	fileShareFreeBytes       = "storage_file_shares.free_capacity_bytes"
	fileShareFreeContext     = "azure_monitor.storage_file_shares.free_capacity"
	fileShareCapacityContext = "azure_monitor.storage_file_shares.capacity"
	gibibyte                 = 1 << 30
)

func TestCollectFileShareCapacityHourlyLifecycle(t *testing.T) {
	const account = "storageone"
	row := testResource(storageAccountType, account, nil)
	metricsRow := testResource(storageAccountType, "metricsaccount", map[string]any{"location": "westus"})
	resourceID := row["id"].(string)
	listPath := resourceID + "/fileServices/default/shares"
	graph := &mockResourceGraph{
		resources: []map[string]any{row, metricsRow},
	}
	metrics := &mockMetricsClient{}
	c := newTestCollectorWithMocks(graph, metrics)
	c.Config = testConfig()
	c.Config.Cloud = "government"
	c.Config.Profiles = ProfilesConfig{
		Mode: profilesModeCombined,
		ModeCombined: &ProfilesModeConfig{
			Entries: []ProfileEntryConfig{
				{Name: storageAccountsProfile, Filters: &ResourceFiltersConfig{
					Regions: []string{"westus"},
				}},
				{Name: fileSharesProfile, Filters: &ResourceFiltersConfig{
					Regions: []string{"eastus"},
				}},
			},
		},
	}
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	now := start
	c.now = func() time.Time { return now }

	var reads []string
	initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
		reads = append(reads, req.URL.Path)
		switch req.URL.Path {
		case listPath:
			if now.Sub(start) >= 2*time.Hour {
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
		case listPath + "/reports":
			switch now.Sub(start) {
			case 65 * time.Minute:
				return azureTestResponse(req, http.StatusNotFound, json.RawMessage(`{"error":{"code":"SubscriptionStateForbidden"}}`))
			case 70 * time.Minute:
				return azureTestResponse(req, http.StatusConflict, json.RawMessage(`{"error":{"code":"StorageAccountOperationInProgress"}}`))
			case time.Hour:
				return azureTestResponse(req, http.StatusServiceUnavailable, json.RawMessage(`{"error":{"code":"ServiceUnavailable"}}`))
			case 0:
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":100,"shareUsageBytes":112742891520}}`))
			default:
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":200,"shareUsageBytes":112742891520}}`))
			}
		default:
			t.Errorf("unexpected ARM request %s", req.URL)
			return azureTestResponse(req, http.StatusNotFound, nil)
		}
	})
	require.NoError(t, c.Check(t.Context()))
	require.Empty(t, reads, "Check only detects eligible accounts")

	engine := newFileShareChartEngine(t, c)
	chartIDs := make(map[string]string)
	retired := make(map[string]bool)
	poll := func(minute int, want map[string]float64, wantReads int) {
		t.Helper()
		now = start.Add(time.Duration(minute) * time.Minute)
		metrics.queryResponse = azmetrics.QueryResourcesResponse{
			MetricResults: azmetrics.MetricResults{
				Values: []azmetrics.MetricData{
					{
						ResourceID: new(strings.ToLower(metricsRow["id"].(string))),
						Values:     []azmetrics.Metric{metricWithAvg("Availability", now, 99)},
					},
					{
						ResourceID: new(strings.ToLower(resourceID)),
						Values:     []azmetrics.Metric{metricWithAvg("Availability", now, 41)},
					},
				},
			},
		}
		series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.NoError(t, err, "minute %d", minute)
		assert.Len(t, reads, wantReads, "minute %d", minute)
		availability, ok := seriesValue(series, "storage_accounts.availability_average{", "metricsaccount")
		require.True(t, ok, "ordinary Azure Monitor collection at minute %d", minute)
		assert.Equal(t, metrix.SampleValue(99), availability)
		_, hasShareAccountAvailability := seriesValue(series, "storage_accounts.availability_average{", account)
		assert.False(t, hasShareAccountAvailability, "account metrics use their own profile filter")

		values := make(map[string]float64)
		attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
		require.NoError(t, err)
		for _, action := range attempt.Plan().Actions {
			switch action := action.(type) {
			case chartengine.CreateChartAction:
				if action.Meta.Context == fileShareFreeContext || action.Meta.Context == fileShareCapacityContext {
					assert.Equal(t, "reports", action.Labels["file_share"])
					chartIDs[action.ChartID] = action.Meta.Context
				}
			case chartengine.UpdateChartAction:
				if _, ok := chartIDs[action.ChartID]; !ok {
					continue
				}
				for _, value := range action.Values {
					if !value.IsEmpty {
						values[value.Name] = chartDimensionNumber(value)
					}
				}
			case chartengine.RemoveChartAction:
				if ctx, ok := chartIDs[action.ChartID]; ok {
					retired[ctx] = true
				}
			}
		}
		require.Len(t, chartIDs, 2)
		if want == nil {
			assert.Empty(t, values, "minute %d must publish a gap", minute)
		} else {
			assert.Equal(t, want, values, "minute %d", minute)
		}
		require.NoError(t, attempt.Commit())
	}

	overQuota := map[string]float64{"free": 0, "used": 105 * gibibyte, "quota": 100 * gibibyte}
	resized := map[string]float64{"free": 95 * gibibyte, "used": 105 * gibibyte, "quota": 200 * gibibyte}
	for minute := 0; minute < 60; minute++ {
		poll(minute, overQuota, 2)
	}
	for minute := 60; minute < 75; minute++ {
		poll(minute, nil, 4+(minute-60)/5)
		require.Empty(t, retired, "share is still in the live inventory at minute %d", minute)
	}
	poll(90, resized, 7)
	// The next complete inventory omits the share. The successful stats retry
	// would otherwise still publish until minute 150.
	poll(119, resized, 7)
	for minute := 120; minute <= 130; minute++ {
		poll(minute, nil, 8)
	}
	assert.Equal(t, map[string]bool{fileShareFreeContext: true, fileShareCapacityContext: true}, retired)
	assert.Equal(
		t,
		[]string{
			listPath,
			listPath + "/reports",
			listPath,
			listPath + "/reports",
			listPath + "/reports",
			listPath + "/reports",
			listPath + "/reports",
			listPath,
		},
		reads,
	)
}

func chartDimensionNumber(value chartengine.UpdateDimensionValue) float64 {
	if value.IsFloat {
		return value.Float64
	}
	return float64(value.Int64)
}

func TestCollectFileShareCapacityRoutesSelectedAccounts(t *testing.T) {
	const (
		sharedName = "reports"
		kql        = "resources | project id, name, type, resourceGroup, location, tags, " +
			"nd_properties_someAccountProperty=tostring(properties.someAccountProperty), " +
			"nd_properties_anotherAccountProperty=tostring(properties.anotherAccountProperty)"
	)
	storeA := testResource(storageAccountType, "storageone", map[string]any{
		"name":                                 "projected-name",
		"nd_properties_someAccountProperty":    "ignored-share-label",
		"nd_properties_anotherAccountProperty": "ignored-field-label",
	})
	storeB := testResource("Microsoft.Storage/storageAccounts", "storagetwo", nil)
	storeC := testResource(
		"Microsoft.Storage/storageAccounts", "storagethree",
		map[string]any{"tags": map[string]any{"workload": "api"}},
	)
	excluded := testResource(
		"Microsoft.Storage/storageAccounts", "storagefour",
		map[string]any{"resourceGroup": "other-group"},
	)
	graph := &mockResourceGraph{
		resources: []map[string]any{storeA, storeB, storeC, excluded},
	}
	metrics := &mockMetricsClient{}
	c := newTestCollectorWithMocks(graph, metrics)
	// Custom profile labels may use names owned by the share or its flattened field.
	stock, err := os.ReadFile("../../config/go.d/azure_monitor.profiles/default/storage_file_shares.yaml")
	require.NoError(t, err)
	profile := string(stock) + `
resource_labels:
  - name: file_share
    property: properties.someAccountProperty
  - name: measure_field
    property: properties.anotherAccountProperty
`
	c.loadProfileCatalog = func() (azureprofiles.Catalog, error) {
		return mustLoadStockCatalog(t, map[string]string{"storage_file_shares.yaml": profile}), nil
	}

	c.Config = testConfig()
	c.Config.Cloud = "government"
	c.Config.Discovery = DiscoveryConfig{
		Mode: discoveryModeQuery,
		ModeQuery: &DiscoveryQueryConfig{
			KQL: kql,
		},
	}
	c.Config.Profiles.ModeExact = &ProfilesModeConfig{
		Entries: []ProfileEntryConfig{{
			Name: fileSharesProfile,
			Filters: &ResourceFiltersConfig{
				ResourceGroups: []string{"rg-a"},
			},
		}},
	}
	c.Config.VirtualNodes = &VirtualNodesConfig{
		ByResourceTag: "workload",
	}
	statsByListPath := map[string]json.RawMessage{
		storeA["id"].(string) + "/fileServices/default/shares": json.RawMessage(
			`{"properties":{"shareQuota":2,"shareUsageBytes":0}}`,
		),
		storeB["id"].(string) + "/fileServices/default/shares": json.RawMessage(
			`{"properties":{"shareQuota":1,"shareUsageBytes":9223372036854775807}}`,
		),
		storeC["id"].(string) + "/fileServices/default/shares": json.RawMessage(
			`{"properties":{"shareQuota":1,"shareUsageBytes":1}}`,
		),
	}
	reads := make(map[string]int)
	initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
		path := req.URL.Path
		reads[path]++
		listPath, isStats := strings.CutSuffix(path, "/"+sharedName)
		stats, ok := statsByListPath[listPath]
		if !ok {
			t.Errorf("request outside the selected accounts: %s", req.URL)
			return azureTestResponse(req, http.StatusNotFound, nil)
		}
		if isStats {
			return azureTestResponse(req, http.StatusOK, stats)
		}
		return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
	})
	require.NoError(t, c.Check(t.Context()))
	assert.Contains(t, graph.lastQuery(), kql)
	assert.Equal(t, []string{"sub-1"}, graph.lastSubscriptions())
	require.Empty(t, reads)
	_, err = collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Zero(t, metrics.calls(), "exact file share collection requires no Azure Monitor Metrics batches")
	require.Len(t, reads, 6)
	for path := range statsByListPath {
		assert.Equal(t, 1, reads[path])
		assert.Equal(t, 1, reads[path+"/"+sharedName])
	}

	wantByScope := map[string]map[string]map[string]float64{
		"": {
			"projected-name": {"free": 2 * gibibyte, "used": 0, "quota": 2 * gibibyte},
			"storagetwo":     {"free": 0, "used": float64(1<<63 - 1), "quota": gibibyte},
		},
		"api": {"storagethree": {"free": gibibyte - 1, "used": 1, "quota": gibibyte}},
	}
	wantDimensions := map[string][]string{fileShareFreeContext: {"free"}, fileShareCapacityContext: {"used", "quota"}}
	// Read both partitions from the committed store. The same file share name
	// must materialize independently for two accounts on the same host.
	scopes := c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()).HostScopes()
	require.Len(t, scopes, len(wantByScope))
	for _, scope := range scopes {
		want, ok := wantByScope[scope.Hostname]
		require.True(t, ok, "unexpected host scope %v", scope)
		engine := newFileShareChartEngine(t, c)
		reader := c.MetricStore().Read(metrix.ReadFlatten(), metrix.ReadHostScope(scope.ScopeKey))
		attempt, err := engine.PreparePlan(reader)
		require.NoError(t, err)
		accountByChartID := make(map[string]string)
		dimensions := make(map[string][]string)
		contextByChartID := make(map[string]string)
		values := make(map[string]map[string]float64)
		for _, action := range attempt.Plan().Actions {
			switch action := action.(type) {
			case chartengine.CreateChartAction:
				if _, ok := wantDimensions[action.Meta.Context]; !ok {
					continue
				}
				contextByChartID[action.ChartID] = action.Meta.Context
				assert.Equal(t, "bytes", action.Meta.Units)
				assert.Equal(t, sharedName, action.Labels["file_share"])
				assert.Equal(t, "rg-a", action.Labels["resource_group"])
				assert.Equal(t, "sub-1", action.Labels["subscription_id"])
				assert.Equal(t, "eastus", action.Labels["region"])
				assert.Equal(t, "Microsoft.Storage/storageAccounts", action.Labels["resource_type"])
				assert.Equal(t, fileSharesProfile, action.Labels["profile"])
				accountByChartID[action.ChartID] = action.Labels["resource_name"]
			case chartengine.CreateDimensionAction:
				if _, ok := accountByChartID[action.ChartID]; ok {
					dimensions[action.ChartID] = append(dimensions[action.ChartID], action.Name)
				}
			case chartengine.UpdateChartAction:
				if name, ok := accountByChartID[action.ChartID]; ok {
					if values[name] == nil {
						values[name] = make(map[string]float64)
					}
					for _, value := range action.Values {
						assert.False(t, value.IsEmpty, "real zero is a published value")
						values[name][value.Name] = chartDimensionNumber(value)
					}
				}
			}
		}
		assert.Len(t, accountByChartID, len(want)*len(wantDimensions))
		for chartID := range accountByChartID {
			assert.ElementsMatch(t, wantDimensions[contextByChartID[chartID]], dimensions[chartID])
		}
		assert.Equal(t, want, values, "scope %q", scope.Hostname)
		require.NoError(t, attempt.Commit())
	}
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollectFileShareCapacityRequiresExplicitProfile(t *testing.T) {
	for name, profiles := range map[string]ProfilesConfig{
		"auto": {Mode: profilesModeAuto},
		"auto with share entry": {
			Mode:     profilesModeAuto,
			ModeAuto: testProfilesModeEntries(fileSharesProfile),
		},
		"exact storage accounts": {
			Mode:      profilesModeExact,
			ModeExact: testProfilesModeEntries(storageAccountsProfile),
		},
		"exact unrelated profile": {
			Mode:      profilesModeExact,
			ModeExact: testProfilesModeEntries("postgres_flexible"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			graph := &mockResourceGraph{
				resources: []map[string]any{
					testResource("Microsoft.Storage/storageAccounts", "storageone", nil),
					testResource("Microsoft.DBforPostgreSQL/flexibleServers", "pg-a", nil),
				},
			}
			metrics := &mockMetricsClient{}
			c := newTestCollectorWithMocks(graph, metrics)
			c.Config = testConfig()
			c.Config.Profiles = profiles
			initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
				t.Errorf("no share profile selected, got ARM request %s", req.URL)
				return azureTestResponse(req, http.StatusNotFound, nil)
			})
			require.NoError(t, c.Check(t.Context()))
			series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			assert.Positive(t, metrics.calls(), "ordinary Azure Monitor profiles still poll metrics")
			_, hasFileShare := seriesValue(series, fileShareFreeBytes)
			assert.False(t, hasFileShare)
			assert.NotContains(t, c.ChartTemplateYAML(), fileShareFreeBytes)
		})
	}
}

func TestCollectFileShareProfilesShareReadsAcrossDiscoveryChanges(t *testing.T) {
	const (
		first  = "files_primary"
		second = "files_secondary"
	)
	dir := t.TempDir()
	for _, name := range []string{first, second} {
		require.NoError(t, writeProfileFile(filepath.Join(dir, name+".yaml"), fmt.Sprintf(`
display_name: Custom File Shares
resource_type: Microsoft.Storage/storageAccounts
selection: explicit
reader: azure_file_shares
template:
  family: Custom File Shares
  context_namespace: %[1]s
  charts:
    - id: am_%[1]s__free_capacity
      title: Custom File Share Capacity
      context: free_capacity
      units: bytes
      type: line
      instances:
        by_labels: [resource_uid, file_share]
      label_promotion: [profile, file_share]
      dimensions:
        - selector: free_capacity_bytes
          name: free
`, name)))
	}
	account := testResource(storageAccountType, "sharedaccount", nil)
	taggedAccount := testResource(storageAccountType, "sharedaccount", map[string]any{
		"tags": map[string]any{"tier": "secondary"},
	})
	graph := &mockResourceGraph{
		resources: []map[string]any{taggedAccount},
	}
	metrics := &mockMetricsClient{}
	c := newTestCollectorWithMocks(graph, metrics)
	c.loadProfileCatalog = func() (azureprofiles.Catalog, error) {
		return azureprofiles.LoadFromDirs([]azureprofiles.DirSpec{{Path: dir}})
	}
	c.Config = testConfig()
	c.Config.Profiles.ModeExact = &ProfilesModeConfig{
		Entries: []ProfileEntryConfig{
			{Name: first},
			{Name: second, Filters: &ResourceFiltersConfig{
				Tags: map[string][]string{"tier": {"secondary"}},
			}},
		},
	}
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	now := start
	c.now = func() time.Time { return now }
	listPath := account["id"].(string) + "/fileServices/default/shares"
	var reads []string
	initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
		reads = append(reads, req.URL.Path)
		switch req.URL.Path {
		case listPath:
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
		case listPath + "/reports":
			return azureTestResponse(
				req,
				http.StatusOK,
				json.RawMessage(`{"properties":{"shareQuota":2,"shareUsageBytes":7}}`),
			)
		default:
			t.Errorf("unexpected ARM request %s", req.URL)
			return azureTestResponse(req, http.StatusNotFound, nil)
		}
	})

	poll := func(minute int, row map[string]any, wantProfiles ...string) {
		t.Helper()
		now = start.Add(time.Duration(minute) * time.Minute)
		graph.setResources([]map[string]any{row})
		series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.NoError(t, err)
		got := make(map[string]metrix.SampleValue)
		for name, value := range series {
			metric, _, _ := strings.Cut(name, "{")
			got[metric] = value
		}
		want := make(map[string]metrix.SampleValue, len(wantProfiles))
		for _, profile := range wantProfiles {
			want[profile+".free_capacity_bytes"] = 2*gibibyte - 7
			want[profile+".file_share.capacity_used_bytes"] = 7
			want[profile+".file_share.capacity_quota_bytes"] = 2 * gibibyte
		}
		assert.Len(t, series, len(want))
		assert.Equal(t, want, got, "minute %d", minute)
		assert.Equal(
			t,
			[]string{listPath, listPath + "/reports"},
			reads,
			"active profiles share one ARM inventory and stats cache",
		)
		assert.Zero(t, metrics.calls(), "reader profiles need no Azure Monitor Metrics requests")
	}
	poll(0, taggedAccount, first, second)
	engine := newFileShareChartEngine(t, c)
	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadFlatten()))
	require.NoError(t, err)
	contexts := make(map[string]string)
	chartIDs := make(map[string]string)
	for _, action := range attempt.Plan().Actions {
		if action, ok := action.(chartengine.CreateChartAction); ok {
			profile := action.Labels["profile"]
			contexts[profile] = action.Meta.Context
			chartIDs[profile] = action.ChartID
			assert.Equal(t, "reports", action.Labels["file_share"])
		}
	}
	assert.Equal(t, map[string]string{
		first:  "azure_monitor." + first + ".free_capacity",
		second: "azure_monitor." + second + ".free_capacity",
	}, contexts)
	require.Len(t, chartIDs, 2)
	assert.NotEqual(t, chartIDs[first], chartIDs[second])
	require.NoError(t, attempt.Commit())
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	poll(1, taggedAccount, first, second)
	poll(5, account, first)
	poll(10, taggedAccount, first, second)
}

func initFileShareTestCollector(t *testing.T, c *Collector, transport azureTestTransport) {
	t.Helper()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(t.Context()) })
	require.NotNil(t, c.management)
	c.management.Client = newWireFileShareClient(t, transport).Client
}

func newFileShareChartEngine(t *testing.T, c *Collector) *chartengine.Engine {
	t.Helper()
	engine, err := chartengine.New(chartengine.WithRuntimeStore(nil))
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))
	return engine
}

func TestAllSourcesUnavailableKeepsPollFailed(t *testing.T) {
	row := testResource(storageAccountType, "storageone", nil)
	metrics := &mockMetricsClient{
		queryErr: errors.New("metrics unavailable"),
	}
	c := newTestCollectorWithMocks(&mockResourceGraph{
		resources: []map[string]any{row},
	}, metrics)
	c.Config = testConfig()
	c.Profiles.ModeExact = testProfilesModeEntries(storageAccountsProfile, fileSharesProfile)
	start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	now := start
	c.now = func() time.Time { return now }
	initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("$expand") != "stats" {
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
		}
		if now.Equal(start) {
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":0}}`))
		}
		return azureTestResponse(req, http.StatusForbidden, nil)
	})
	require.NoError(t, c.Check(t.Context()))
	for _, elapsed := range []time.Duration{0, time.Minute, time.Hour, time.Hour + time.Minute} {
		now = start.Add(elapsed)
		points, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		if elapsed < time.Hour {
			require.NoError(t, err, "a fresh or cached Files reading is usable")
			v, ok := seriesValue(points, fileShareFreeBytes)
			require.True(t, ok)
			require.EqualValues(t, gibibyte, v)
		} else {
			require.ErrorContains(t, err, "all Azure Monitor batch queries failed", "a known share with unknown capacity cannot make a failed poll successful")
		}
	}
}
