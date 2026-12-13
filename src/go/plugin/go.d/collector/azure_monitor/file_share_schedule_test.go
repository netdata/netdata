// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"path"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestFileShareBacklogCarriesAcrossPolls(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	var pages, reads int
	visited := make(map[string]bool)
	c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("$expand") == "stats" {
			name := path.Base(req.URL.Path)
			require.False(t, visited[name], "repeated stats request for %s", name)
			visited[name] = true
			reads++
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":0}}`))
		}
		pages++
		page := pages - 1
		shares := make([]map[string]string, 40)
		for i := range shares {
			shares[i] = map[string]string{"name": fmt.Sprintf("share-%03d", page*len(shares)+i)}
		}
		reply := map[string]any{"value": shares}
		if page == 0 {
			reply["nextLink"] = "?page=2"
		}
		return azureTestResponse(req, http.StatusOK, reply)
	})
	for poll, expectedReads := range []int{32, 64, 82, 82} {
		series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.NoError(t, err)
		require.Equal(t, expectedReads, pages+reads, "poll %d", poll)
		require.Len(t, series, 3*80, "all shares in the complete inventory stay visible")
		available := 0
		for _, value := range series {
			if !math.IsNaN(value) {
				available++
			}
		}
		require.Equal(t, 3*reads, available, "each successful reading remains available")
		now = now.Add(time.Minute)
	}
	require.Equal(t, 2, pages)
	require.Len(t, visited, 80)
}

func TestFileShareThrottleAndIncompleteInventory(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	var reads []string
	c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
		name := path.Base(req.URL.Path)
		reads = append(reads, name)
		switch {
		case now.Equal(start):
			resp, err := azureTestResponse(req, http.StatusTooManyRequests, nil)
			resp.Header.Set("Retry-After", "600")
			return resp, err
		case name != "shares":
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":10,"shareUsageBytes":0}}`))
		case now.Equal(start.Add(70 * time.Minute)):
			// A repeated continuation makes the inventory incomplete. The existing
			// share can still publish if its own due stats GET succeeds.
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[],"nextLink":"?page=2"}`))
		default:
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"active"}]}`))
		}
	})
	for _, step := range []struct {
		minute  int
		reads   []string
		present bool
	}{
		{0, []string{"shares"}, false},
		{1, nil, false},
		{9, nil, false},
		{10, []string{"shares", "active"}, true},
		{69, nil, true},
		{70, []string{"shares", "active", "shares"}, true},
		{71, nil, true},
	} {
		now = start.Add(time.Duration(step.minute) * time.Minute)
		reads = nil
		series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		if step.minute < 10 {
			require.ErrorContains(t, err, "file share inventory", "throttled inventory stays unavailable through Retry-After")
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, step.reads, reads, "minute %d", step.minute)
		free, ok := seriesValue(series, fileShareFreeBytes, "active")
		require.Equal(t, step.present, ok, "minute %d", step.minute)
		if step.present {
			require.EqualValues(t, 10*gibibyte, free, "minute %d", step.minute)
		}
	}
}

func newFileShareScheduleCollector(t *testing.T, now *time.Time, transport azureTestTransport, otherAccounts ...string) *Collector {
	t.Helper()
	rg := &mockResourceGraph{resources: []map[string]any{testResource(storageAccountType, "myaccount", nil)}}
	for _, account := range otherAccounts {
		rg.resources = append(rg.resources, testResource(storageAccountType, account, nil))
	}
	c := newTestCollectorWithMocks(rg, &mockMetricsClient{})
	c.Config = testConfig()
	c.Profiles.ModeExact = testProfilesModeEntries(fileSharesProfile)
	c.now = func() time.Time { return *now }
	initFileShareTestCollector(t, c, transport)
	require.NoError(t, c.Check(t.Context()))
	return c
}

func collectFileShareCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	require.NoError(t, cycle.CommitCycleSuccess())
	return nil
}

func fileShareCapacitySamples(c *Collector) map[string]metrix.SampleValue {
	samples := make(map[string]metrix.SampleValue)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachByName(fileShareFreeBytes, func(labels metrix.LabelView, v metrix.SampleValue) {
		name, _ := labels.Get("file_share")
		samples[name] = v
	})
	return samples
}

func TestFileShareContinuesInventoryAfterPageTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		var pages []string
		var stats []string
		c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
			if req.URL.Query().Get("$expand") == "stats" {
				stats = append(stats, path.Base(req.URL.Path))
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":0}}`))
			}
			page := req.URL.Query().Get("page")
			pages = append(pages, page)
			if page == "" {
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"first"}],"nextLink":"?page=2"}`))
			}
			if len(pages) == 2 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"second"}]}`))
		})
		c.Timeout = confopt.Duration(200 * time.Millisecond)
		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share inventory unavailable")
		require.Equal(t, []string{"", "2"}, pages)
		require.Empty(t, stats)
		now = now.Add(4 * time.Minute)
		require.ErrorContains(t, collectFileShareCycle(t, c, t.Context()), "file share inventory unavailable")
		require.Equal(t, []string{"", "2"}, pages, "the timed-out continuation backs off")
		require.Empty(t, fileShareCapacitySamples(c), "partial inventory cannot create share charts")
		now = now.Add(time.Minute)
		require.NoError(t, collectFileShareCycle(t, c, t.Context()))
		require.Equal(t, []string{"", "2", "2"}, pages)
		require.ElementsMatch(t, []string{"first", "second"}, stats)
	})
}

func TestSlowFileShareAccountYieldsToOtherDueAccounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
		now := start
		var order []string
		c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
			account := path.Base(path.Dir(path.Dir(path.Dir(req.URL.Path))))
			order = append(order, account)
			if account == "myaccount" {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		}, "otheraccount")
		c.Timeout = confopt.Duration(200 * time.Millisecond)

		for _, elapsed := range []time.Duration{0, time.Minute, 5 * time.Minute} {
			now = start.Add(elapsed)
			require.NoError(t, collectFileShareCycle(t, c, t.Context()), "another account has fresh empty inventory")
		}
		require.Equal(t, []string{"myaccount", "otheraccount", "myaccount"}, order)
	})
}

func TestFileShareOnlyInventoryFailureAndRecovery(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	reads := 0
	c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
		reads++
		switch {
		case now.Before(start.Add(time.Hour)):
			return azureTestResponse(req, http.StatusForbidden, nil)
		case now.Before(start.Add(2 * time.Hour)):
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		case req.URL.Query().Get("$expand") == "stats":
			return azureTestResponse(req, http.StatusForbidden, nil)
		default:
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
		}
	})
	for _, minute := range []int{0, 1, 60, 61, 120, 121} {
		now = start.Add(time.Duration(minute) * time.Minute)
		err := collectFileShareCycle(t, c, t.Context())
		switch {
		case minute < 60:
			require.ErrorContains(t, err, "file share inventory")
			require.Equal(t, 1, reads, "report inventory failure without retrying before the backoff expires")
		case minute < 120:
			require.NoError(t, err, "a successful empty list is a valid observation")
			require.Empty(t, fileShareCapacitySamples(c))
			require.Equal(t, 2, reads)
		default:
			require.ErrorContains(t, err, "file share capacity unavailable")
			require.Empty(t, fileShareCapacitySamples(c), "a failed poll publishes nothing")
			require.Equal(t, 4, reads)
		}
	}
}

func TestFileShareInventoryFailureIsIsolated(t *testing.T) {
	for _, tc := range []struct {
		name          string
		healthyPeer   bool
		normalMetrics bool
	}{
		{name: "another account has a successful empty inventory", healthyPeer: true},
		{name: "ordinary Metrics queries succeed", normalMetrics: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := []map[string]any{testResource(storageAccountType, "denied", nil)}
			if tc.healthyPeer {
				rows = append(rows, testResource(storageAccountType, "healthy", nil))
			}
			metrics := &mockMetricsClient{}
			c := newTestCollectorWithMocks(&mockResourceGraph{resources: rows}, metrics)
			c.Config = testConfig()
			profiles := []string{fileSharesProfile}
			if tc.normalMetrics {
				profiles = append(profiles, storageAccountsProfile)
			}
			c.Profiles.ModeExact = testProfilesModeEntries(profiles...)
			reads := 0
			initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
				reads++
				if req.URL.Path == rows[0]["id"].(string)+"/fileServices/default/shares" {
					return azureTestResponse(req, http.StatusForbidden, nil)
				}
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
			})
			_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			require.Equal(t, len(rows), reads)
			require.Equal(t, tc.normalMetrics, metrics.calls() > 0)
		})
	}
}

func TestFileShareColdSubscriptionHold(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	reads := 0
	c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
		reads++
		resp, err := azureTestResponse(req, http.StatusTooManyRequests, nil)
		resp.Header.Set("Retry-After", "600")
		resp.Header.Set("x-ms-ratelimit-remaining-subscription-reads", "0")
		return resp, err
	}, "otheraccount")
	for range 2 {
		_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.ErrorContains(t, err, "file share inventory")
		require.Equal(t, 1, reads, "subscription hold prevents the sibling read")
		now = now.Add(time.Minute)
	}
}

func TestFileShareRemovedAccountWaitsForUsefulSource(t *testing.T) {
	gone := testResource(storageAccountType, "removed", nil)
	denied := testResource(storageAccountType, "denied", nil)
	graph := &mockResourceGraph{resources: []map[string]any{gone, denied}}
	c := newTestCollectorWithMocks(graph, &mockMetricsClient{})
	c.Config = testConfig()
	c.Profiles.ModeExact = testProfilesModeEntries(fileSharesProfile)
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }
	allowed := false
	initFileShareTestCollector(t, c, func(req *http.Request) (*http.Response, error) {
		switch {
		case req.URL.Path == denied["id"].(string)+"/fileServices/default/shares":
			if allowed {
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
			}
			return azureTestResponse(req, http.StatusForbidden, nil)
		case req.URL.Query().Get("$expand") == "stats":
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":7}}`))
		default:
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
		}
	})
	require.NoError(t, c.Check(t.Context()))

	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err, "the accessible account has current capacity")
	_, ok := seriesValue(series, fileShareFreeBytes, "reports")
	require.True(t, ok)

	// Discovery drops the accessible account. Nothing useful remains, so the
	// failure is reported and the removal waits for a frame that can commit.
	graph.setResources([]map[string]any{denied})
	now = now.Add(10 * time.Minute)
	_, err = collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.ErrorContains(t, err, "file share inventory unavailable")

	allowed = true
	now = now.Add(time.Hour)
	series, err = collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err, "a complete empty inventory is current evidence")
	_, ok = seriesValue(series, fileShareFreeBytes, "reports")
	require.False(t, ok, "the departed account's share is no longer published")
}
