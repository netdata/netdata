// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/require"
)

const (
	armSubscriptionQuotaHeader         = "x-ms-ratelimit-remaining-subscription-reads"
	armSubscriptionGlobalQuotaHeader   = "x-ms-ratelimit-remaining-subscription-global-reads"
	armTenantQuotaHeader               = "x-ms-ratelimit-remaining-tenant-reads"
	armSubscriptionProviderQuotaHeader = "x-ms-ratelimit-remaining-subscription-resource-requests"
	armTenantProviderQuotaHeader       = "x-ms-ratelimit-remaining-tenant-resource-requests"
	armSubscriptionCollectionHeader    = "x-ms-ratelimit-remaining-subscription-resource-entities-read"
	armTenantCollectionHeader          = "x-ms-ratelimit-remaining-tenant-resource-entities-read"
)

func TestARMReadScopesFollowWireHeaders(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name     string
		header   string
		throttle string
		held     []string
	}{
		{"ambiguous list", "", "list", []string{"continuation"}},
		{"ambiguous share", "", "stats", []string{"stats"}},
		{"ambiguous definition", "", "definitions", []string{"definitions"}},
		{"subscription collection", armSubscriptionCollectionHeader, "list", []string{"continuation", "same-region list", "unknown-region list"}},
		{"subscription collection from unknown region", armSubscriptionCollectionHeader, "unknown-region list", []string{"continuation", "same-region list", "other-region list", "unknown-region list"}},
		{"tenant collection", armTenantCollectionHeader, "list", []string{"continuation", "same-region list", "other-region list", "other-subscription list", "unknown-region list", "other-subscription unknown-region list"}},
		{"subscription provider", armSubscriptionProviderQuotaHeader, "list", []string{"continuation", "same-region list", "unknown-region list", "stats", "peer stats", "unknown-region stats"}},
		{"subscription provider from unknown region", armSubscriptionProviderQuotaHeader, "unknown-region list", []string{"continuation", "same-region list", "other-region list", "unknown-region list", "stats", "peer stats", "unknown-region stats"}},
		{"tenant provider", armTenantProviderQuotaHeader, "list", []string{"continuation", "same-region list", "other-region list", "other-subscription list", "unknown-region list", "other-subscription unknown-region list", "stats", "peer stats", "unknown-region stats"}},
		{"subscription reads", armSubscriptionQuotaHeader, "list", []string{"continuation", "same-region list", "other-region list", "unknown-region list", "stats", "peer stats", "unknown-region stats", "definitions", "different namespace"}},
		{"subscription reads across principals", armSubscriptionGlobalQuotaHeader, "list", []string{"continuation", "same-region list", "other-region list", "unknown-region list", "stats", "peer stats", "unknown-region stats", "definitions", "different namespace"}},
		{"tenant reads", armTenantQuotaHeader, "list", []string{"continuation", "same-region list", "other-region list", "other-subscription list", "unknown-region list", "other-subscription unknown-region list", "stats", "peer stats", "unknown-region stats", "definitions", "different namespace"}},
		{"extension provider", armSubscriptionProviderQuotaHeader, "definitions", []string{"definitions", "different namespace"}},
		{"collection header on stats", armSubscriptionCollectionHeader, "stats", []string{"stats"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wireReads := 0
			client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
				wireReads++
				if wireReads == 1 {
					resp, err := recoveryWireError(req, http.StatusTooManyRequests, "TooManyRequests")
					resp.Header.Set("Retry-After", "600")
					if tc.header != "" {
						resp.Header.Set(tc.header, " 0 ")
					}
					if tc.header == armSubscriptionGlobalQuotaHeader {
						// The caller's own bucket can still have tokens.
						resp.Header.Set(armSubscriptionQuotaHeader, "249")
					}
					return resp, err
				}
				if req.URL.Query().Get("$expand") == "stats" {
					return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":0}}`))
				}
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
			})
			client.now = func() time.Time { return start }
			account := makeARMTestAccount("sub-1", "first", "eastus")
			sameRegion := makeARMTestAccount("sub-1", "second", "EastUS")
			otherRegion := makeARMTestAccount("sub-1", "third", "westus")
			otherSub := makeARMTestAccount("sub-2", "fourth", "eastus")
			unknownRegion := makeARMTestAccount("sub-1", "fifth", "")
			otherSubUnknown := makeARMTestAccount("sub-2", "sixth", "")
			alias := account
			alias.ID = strings.ToUpper(account.ID)
			list := func(target resourceInfo, continuation string) func() error {
				return func() error {
					_, _, err := client.listFileShares(t.Context(), target, continuation)
					return err
				}
			}
			stats := func(target resourceInfo, share string) func() error {
				return func() error {
					_, err := client.fileShareFreeBytes(t.Context(), target, share)
					return err
				}
			}
			definitions := func(target resourceInfo, namespace string) func() error {
				return func() error {
					_, err := client.listMetricDefinitions(t.Context(), definitionKey{target.ID, namespace})
					return err
				}
			}
			first := map[string]func() error{
				"list":                list(account, ""),
				"unknown-region list": list(unknownRegion, ""),
				"stats":               stats(account, "reports"),
				"definitions":         definitions(account, "Microsoft.Storage/storageAccounts"),
			}
			require.True(t, armThrottled(first[tc.throttle]()))
			for _, read := range []struct {
				name string
				get  func() error
			}{
				{"continuation", list(alias, "?page=2")},
				{"same-region list", list(sameRegion, "")},
				{"other-region list", list(otherRegion, "")},
				{"other-subscription list", list(otherSub, "")},
				{"unknown-region list", list(unknownRegion, "")},
				{"other-subscription unknown-region list", list(otherSubUnknown, "")},
				{"stats", stats(alias, "reports")},
				{"peer stats", stats(account, "archive")},
				{"unknown-region stats", stats(unknownRegion, "reports")},
				{"definitions", definitions(alias, "microsoft.storage/storageaccounts")},
				{"different namespace", definitions(account, "Microsoft.Storage/storageAccounts/fileServices")},
			} {
				before := wireReads
				err := read.get()
				if slices.Contains(tc.held, read.name) {
					var hold *armReadHold
					require.ErrorAs(t, err, &hold, read.name)
					require.Equal(t, start.Add(10*time.Minute), hold.until, read.name)
					require.Equal(t, before, wireReads, read.name)
				} else {
					require.NoError(t, err, read.name)
					require.Equal(t, before+1, wireReads, read.name)
				}
			}
		})
	}
}

func TestARMReadSuccessfulQuotaEvidenceAndServerDeadline(t *testing.T) {
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	reads := 0
	client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
		reads++
		if reads == 2 {
			// Response quota is evidence even when the payload is unusable.
			resp, err := azureTestResponse(req, http.StatusOK, json.RawMessage(`{"unexpected":true}`))
			resp.Header.Set(armSubscriptionQuotaHeader, "0")
			resp.Header.Set("x-ms-retry-after-ms", "5000")
			resp.Header.Set("Retry-After", start.Add(30*time.Second).Format(http.TimeFormat))
			return resp, err
		}
		resp, err := azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		resp.Header.Set(armSubscriptionQuotaHeader, "0")
		resp.Header.Set("Retry-After", "0")
		return resp, err
	})
	client.now = func() time.Time { return now }
	account := makeARMTestAccount("sub-1", "first", "eastus")
	peer := makeARMTestAccount("sub-1", "second", "westus")
	_, _, err := client.listFileShares(t.Context(), account, "")
	require.NoError(t, err)
	_, _, err = client.listFileShares(t.Context(), peer, "")
	require.ErrorContains(t, err, "missing value", "successful zero is not a throttle by itself")
	now = start.Add(5 * time.Second)
	_, err = client.listMetricDefinitions(t.Context(), definitionKey{account.ID, storageAccountType})
	var hold *armReadHold
	require.ErrorAs(t, err, &hold)
	require.Equal(t, start.Add(30*time.Second), hold.until)
	require.Equal(t, 2, reads)
	now = hold.until
	_, err = client.listMetricDefinitions(t.Context(), definitionKey{account.ID, storageAccountType})
	require.NoError(t, err)
	require.Equal(t, 3, reads)
}

func TestARMReadFreshThrottleAfterOutOfOrderSuccess(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		waiting := make(chan struct{})
		resume := make(chan struct{})
		client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(req.URL.Path, "/storageAccounts/earlier/"):
				close(waiting)
				<-resume
			case strings.Contains(req.URL.Path, "/storageAccounts/later/"):
				resp, err := recoveryWireDefinitions(req, "A")
				resp.Header.Set(armSubscriptionQuotaHeader, "1")
				return resp, err
			}
			resp, err := recoveryWireError(req, http.StatusTooManyRequests, "TooManyRequests")
			resp.Header.Set(armSubscriptionQuotaHeader, "0")
			return resp, err
		})
		files := makeARMTestAccount("sub-1", "files", "eastus")
		earlier := makeARMTestAccount("sub-1", "earlier", "eastus")
		later := makeARMTestAccount("sub-1", "later", "eastus")
		_, _, err := client.listFileShares(t.Context(), files, "")
		require.True(t, armThrottled(err))
		time.Sleep(time.Minute)

		finished := make(chan error, 1)
		go func() {
			_, err := client.listMetricDefinitions(t.Context(), definitionKey{earlier.ID, storageAccountType})
			finished <- err
		}()
		select {
		case <-waiting:
		case err := <-finished:
			t.Fatalf("earlier request did not reach transport: %v", err)
		}
		_, err = client.listMetricDefinitions(t.Context(), definitionKey{later.ID, storageAccountType})
		close(resume)
		require.NoError(t, err)
		require.True(t, armThrottled(<-finished))

		_, _, err = client.listFileShares(t.Context(), files, "")
		var hold *armReadHold
		require.ErrorAs(t, err, &hold)
		require.Equal(t, time.Now().Add(time.Minute), hold.until, "the successful refill resets the streak and the later 429 starts a new hold")
	})
}

func TestARMReadUnknownLocationUsesLatestRegionDeadline(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	start := now
	client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
		var retry string
		switch {
		case strings.Contains(req.URL.Path, "/eastern/"):
			retry = "600"
		case strings.Contains(req.URL.Path, "/western/"):
			retry = "120"
		default:
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		}
		resp, err := recoveryWireError(req, http.StatusTooManyRequests, "TooManyRequests")
		resp.Header.Set(armSubscriptionCollectionHeader, "0")
		resp.Header.Set("Retry-After", retry)
		return resp, err
	})
	client.now = func() time.Time { return now }
	east := makeARMTestAccount("sub-1", "eastern", "eastus")
	west := makeARMTestAccount("sub-1", "western", "westus")
	unknown := makeARMTestAccount("sub-1", "unknown", "")
	_, _, err := client.listFileShares(t.Context(), east, "")
	require.True(t, armThrottled(err))
	_, _, err = client.listFileShares(t.Context(), west, "")
	require.True(t, armThrottled(err), "the east hold leaves a known west request eligible")

	now = now.Add(2 * time.Minute)
	_, _, err = client.listFileShares(t.Context(), unknown, "")
	var hold *armReadHold
	require.ErrorAs(t, err, &hold)
	require.Equal(t, start.Add(10*time.Minute), hold.until)
	now = hold.until
	_, _, err = client.listFileShares(t.Context(), unknown, "")
	require.NoError(t, err)
}

func TestARMReadNonThrottleFailureLeavesBackoffIntact(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	reads := 0
	client := newWireFileShareClient(t, func(req *http.Request) (*http.Response, error) {
		reads++
		if reads == 2 {
			resp, err := recoveryWireError(req, http.StatusForbidden, "AuthorizationFailed")
			resp.Header.Set(armSubscriptionQuotaHeader, "0")
			resp.Header.Set("Retry-After", "600")
			return resp, err
		}
		return recoveryWireError(req, http.StatusTooManyRequests, "TooManyRequests")
	})
	client.now = func() time.Time { return now }
	account := makeARMTestAccount("sub-1", "first", "eastus")
	_, _, err := client.listFileShares(t.Context(), account, "")
	require.True(t, armThrottled(err))
	now = now.Add(time.Minute)
	_, _, err = client.listFileShares(t.Context(), account, "")
	require.ErrorContains(t, err, "AuthorizationFailed")
	_, _, err = client.listFileShares(t.Context(), account, "")
	require.True(t, armThrottled(err), "403 did not establish the broad quota hold")
	_, _, err = client.listFileShares(t.Context(), account, "")
	var hold *armReadHold
	require.ErrorAs(t, err, &hold)
	require.Equal(t, now.Add(2*time.Minute), hold.until, "403 did not reset the headerless backoff")
	require.Equal(t, 3, reads)
}

func TestCollectSharesAndDefinitionsShareARMQuota(t *testing.T) {
	for _, tc := range []struct {
		first, header string
	}{
		{"definitions", armSubscriptionQuotaHeader},
		{"definitions", armTenantQuotaHeader},
		{"list", armSubscriptionQuotaHeader},
	} {
		t.Run(tc.first+"/"+tc.header, func(t *testing.T) {
			start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			now := start
			c := newTestCollectorWithMocks(&mockResourceGraph{resources: []map[string]any{
				testResource(storageAccountType, "armstorage", nil),
			}}, &mockMetricsClient{})
			c.Config = testConfig()
			c.Profiles.Mode = profilesModeCombined
			c.Profiles.ModeCombined = testProfilesModeEntries(fileSharesProfile)
			c.Limits.MaxConcurrency = 1
			c.now = func() time.Time { return now }
			var mu sync.Mutex
			var reads []string
			var batchSuccesses int
			initRecoveryWire(t, c, func(req *http.Request) (*http.Response, error) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case strings.HasSuffix(req.URL.Path, "/providers/Microsoft.Insights/metricDefinitions"):
					reads = append(reads, "definitions")
				case strings.HasSuffix(req.URL.Path, "/fileServices/default/shares"):
					reads = append(reads, "list")
				default:
					return nil, fmt.Errorf("unexpected ARM operation %s", req.URL.Path)
				}
				resp, err := recoveryWireError(req, http.StatusTooManyRequests, "TooManyRequests")
				resp.Header.Set("Retry-After", "600")
				resp.Header.Set(tc.header, "0")
				return resp, err
			}, func(req *http.Request, query recoveryWireQuery) (*http.Response, error) {
				if (tc.first == "definitions" || !now.Equal(start)) && len(query.Names) > 1 {
					return recoveryWireError(req, http.StatusBadRequest, "BadRequest")
				}
				batchSuccesses++
				return recoveryWireTotals(req, query, 5)
			})
			_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			now = start.Add(time.Minute)
			_, err = collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			require.Equal(t, []string{tc.first}, reads)
			require.Positive(t, batchSuccesses, "ARM read quota leaves Metrics batch eligible")
		})
	}
}

func TestCollectFileShareListQuotaLeavesStatsEligible(t *testing.T) {
	for _, tc := range []struct {
		name  string
		retry string
	}{
		{"future server deadline", "600"},
		{"zero retry window", "0"},
		{"expired server deadline", time.Date(2026, 1, 1, 11, 59, 59, 0, time.UTC).Format(http.TimeFormat)},
		{"no retry header", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testCollectFileShareListQuotaLeavesStatsEligible(t, tc.retry)
		})
	}
}

func testCollectFileShareListQuotaLeavesStatsEligible(t *testing.T, retry string) {
	t.Helper()
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := start
	accounts := make([]string, 35)
	for i := range accounts {
		accounts[i] = fmt.Sprintf("storage%03d", i)
	}
	var lists, stats int
	c := newFileShareScheduleCollector(t, &now, func(req *http.Request) (*http.Response, error) {
		if req.URL.Query().Get("$expand") == "stats" {
			stats++
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"properties":{"shareQuota":1,"shareUsageBytes":0}}`))
		}
		lists++
		if now.Before(start.Add(time.Hour)) {
			if strings.Contains(req.URL.Path, "/myaccount/") {
				return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[{"name":"reports"}]}`))
			}
			return azureTestResponse(req, http.StatusOK, json.RawMessage(`{"value":[]}`))
		}
		resp, err := recoveryWireError(req, http.StatusTooManyRequests, "TooManyRequests")
		if retry != "" {
			resp.Header.Set("Retry-After", retry)
		}
		resp.Header.Set(armSubscriptionCollectionHeader, "0")
		return resp, err
	}, accounts...)
	for _, elapsed := range []time.Duration{0, time.Minute, 2 * time.Minute} {
		now = start.Add(elapsed)
		_, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
		require.NoError(t, err)
	}
	require.Equal(t, 36, lists)
	require.Equal(t, 1, stats)

	lists = 0
	now = start.Add(time.Hour + 2*time.Minute)
	series, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	require.Equal(t, 1, lists, "all other due lists obey the same Storage collection hold")
	require.Equal(t, 2, stats, "a separate stats read remains eligible for the throttled account")
	value, present := seriesValue(series, fileShareFreeBytes, "reports")
	require.True(t, present)
	require.EqualValues(t, gibibyte, value)
}

func makeARMTestAccount(subscription, name, region string) resourceInfo {
	return resourceInfo{
		ID:     "/subscriptions/" + subscription + "/resourceGroups/test/providers/Microsoft.Storage/storageAccounts/" + name,
		Region: region,
	}
}
