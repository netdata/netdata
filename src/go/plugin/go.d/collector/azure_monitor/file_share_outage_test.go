// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/monitor/query/azmetrics"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
)

// The stock combined job: account metrics and share capacity for the same account.
func TestFileShareRemovalDuringMetricsOutage(t *testing.T) {
	tests := map[string]struct {
		inventory string
		wantErr   string
	}{
		"complete empty inventory keeps the frame": {
			inventory: `{"value":[]}`,
		},
		"remaining share without capacity fails the poll": {
			inventory: `{"value":[{"name":"other"}]}`,
			wantErr:   "file share capacity unavailable",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			row := testResource(storageAccountType, "storageone", nil)
			rid := row["id"].(string)
			path := rid + "/fileServices/default/shares"
			start := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
			now := start
			metrics := &mockMetricsClient{}
			c := newTestCollectorWithMocks(&mockResourceGraph{resources: []map[string]any{row}}, metrics)
			c.Config = testConfig()
			c.Profiles = ProfilesConfig{
				Mode:         profilesModeCombined,
				ModeCombined: testProfilesModeEntries(fileSharesProfile),
			}
			c.now = func() time.Time { return now }
			lists := 0
			initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
				switch req.URL.Path {
				case path:
					lists++
					if now.Equal(start) {
						return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
					}
					if now.Before(start.Add(2 * time.Hour)) {
						return azureTestResponse(req, http.StatusOK, json.RawMessage(tc.inventory))
					}
				case path + "/reports":
					return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":7,"shareUsageBytes":0}}`))
				}
				return azureTestResponse(req, http.StatusForbidden, json.RawMessage(`{"error":{"code":"AuthorizationFailed"}}`))
			})
			require.NoError(t, c.Check(t.Context()))
			poll := func(at time.Duration, delta float64) (map[string]metrix.SampleValue, error) {
				now = start.Add(at)
				metrics.mu.Lock()
				metrics.queryErr = errors.New("Metrics offline")
				if delta > 0 {
					metrics.queryErr = nil
					metrics.queryResponse = azmetrics.QueryResourcesResponse{MetricResults: azmetrics.MetricResults{
						Values: []azmetrics.MetricData{{ResourceID: new(rid), Values: []azmetrics.Metric{metricWithTotal("Transactions", now, delta)}}},
					}}
				}
				metrics.mu.Unlock()
				return collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			}

			series, err := poll(0, 7)
			require.NoError(t, err)
			_, ok := seriesValue(series, fileShareFreeBytes, "reports")
			require.True(t, ok)

			for _, at := range []time.Duration{time.Hour, time.Hour + time.Minute} {
				series, err = poll(at, 0)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
					require.ErrorContains(t, err, "all Azure Monitor batch queries failed")
					continue
				}
				require.NoError(t, err, "Storage answered this hour, so the removal is published")
				_, ok = seriesValue(series, fileShareFreeBytes, "reports")
				require.False(t, ok)
			}
			require.Equal(t, 2, lists)

			_, err = poll(2*time.Hour, 0)
			require.ErrorContains(t, err, "file share inventory unavailable", "a failed refresh ends the empty inventory's validity")

			series, err = poll(2*time.Hour+time.Minute, 4)
			require.NoError(t, err)
			total, ok := seriesValue(series, "storage_accounts.transactions_total{", "storageone")
			require.True(t, ok)
			require.EqualValues(t, 11, total, "the counter continues from its running total")
			_, ok = seriesValue(series, fileShareFreeBytes, "reports")
			require.False(t, ok)
		})
	}
}
