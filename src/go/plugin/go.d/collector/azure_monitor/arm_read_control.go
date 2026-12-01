// SPDX-License-Identifier: GPL-3.0-or-later

package azure_monitor

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
)

type armReadOperation uint8

const (
	armListFileShares armReadOperation = iota
	armGetFileShareStats
	armListMetricDefinitions
)

type armReadRequest struct {
	operation                   armReadOperation
	subscription, region        string
	resourceID, targetQualifier string
}

func armFileShareRequest(account resourceInfo, share string) armReadRequest {
	op := armListFileShares
	if share != "" {
		op = armGetFileShareStats
	}
	region := normalizeRegion(account.Region)
	if region == "global" {
		region = ""
	}
	return newARMReadRequest(op, account.ID, share, region)
}

func armDefinitionsRequest(key definitionKey) armReadRequest {
	// The Microsoft.Insights extension operation has its own provider scope.
	return newARMReadRequest(armListMetricDefinitions, key.resourceID, key.namespace, "")
}

func newARMReadRequest(op armReadOperation, id, qualifier, region string) armReadRequest {
	resource := strings.ToLower(strings.Trim(id, "/"))
	root, rest, _ := strings.Cut(resource, "/")
	subscription, _, _ := strings.Cut(rest, "/")
	if root != "subscriptions" {
		subscription = ""
	}
	return armReadRequest{
		operation: op, subscription: subscription, region: region,
		resourceID: resource, targetQualifier: strings.ToLower(qualifier),
	}
}

type armReadScope uint8

const (
	armExactRead armReadScope = iota
	armSubscriptionRead
	armSubscriptionGlobalRead
	armTenantRead
	armSubscriptionProviderRead
	armTenantProviderRead
	armSubscriptionProviderList
	armTenantProviderList
	armReadScopeCount
)

// Resource type quota headers describe provider overrides. The remaining reads
// headers without a resource type apply across the job's management readers.
// The global header counts a subscription's reads across all callers.
var armQuotaHeaders = [armReadScopeCount]string{
	armSubscriptionRead:         "x-ms-ratelimit-remaining-subscription-reads",
	armSubscriptionGlobalRead:   "x-ms-ratelimit-remaining-subscription-global-reads",
	armTenantRead:               "x-ms-ratelimit-remaining-tenant-reads",
	armSubscriptionProviderRead: "x-ms-ratelimit-remaining-subscription-resource-requests",
	armTenantProviderRead:       "x-ms-ratelimit-remaining-tenant-resource-requests",
	armSubscriptionProviderList: "x-ms-ratelimit-remaining-subscription-resource-entities-read",
	armTenantProviderList:       "x-ms-ratelimit-remaining-tenant-resource-entities-read",
}

type armReadKey struct {
	scope                          armReadScope
	operation                      armReadOperation
	subscription, provider, region string
	resourceID, targetQualifier    string
	knownRegions                   bool // Summary read only by requests with unknown locations.
}

func (k armReadKey) knownRegionSummary() armReadKey {
	k.region = ""
	k.knownRegions = true
	return k
}

func (r armReadRequest) keys() [armReadScopeCount]armReadKey {
	provider := "microsoft.storage/storageaccounts/fileservices/shares"
	if r.operation == armListMetricDefinitions {
		provider = "microsoft.insights/metricdefinitions"
	}
	keys := [armReadScopeCount]armReadKey{
		armExactRead:          {scope: armExactRead, operation: r.operation, resourceID: r.resourceID, targetQualifier: r.targetQualifier},
		armTenantRead:         {scope: armTenantRead},
		armTenantProviderRead: {scope: armTenantProviderRead, provider: provider},
	}
	if r.subscription != "" {
		keys[armSubscriptionRead] = armReadKey{scope: armSubscriptionRead, subscription: r.subscription}
		keys[armSubscriptionGlobalRead] = armReadKey{scope: armSubscriptionGlobalRead, subscription: r.subscription}
		keys[armSubscriptionProviderRead] = armReadKey{scope: armSubscriptionProviderRead, subscription: r.subscription, provider: provider, region: r.region}
	}
	if r.operation != armGetFileShareStats {
		keys[armTenantProviderList] = armReadKey{scope: armTenantProviderList, provider: provider}
		if r.subscription != "" {
			keys[armSubscriptionProviderList] = armReadKey{scope: armSubscriptionProviderList, subscription: r.subscription, provider: provider, region: r.region}
		}
	}
	return keys
}

// Each management client owns its cloud endpoint and credential scope. These
// keys never cross clients, even when their resource IDs or subscriptions match.
type armReadControl struct {
	mu       sync.Mutex
	lastRead uint64
	holds    map[armReadKey]armReadState
}

type armReadState struct {
	until                   time.Time
	backoff                 time.Duration
	suppressFallbackThrough uint64
}

type armReadHold struct {
	scope armReadScope
	until time.Time
}

func (h *armReadHold) Error() string {
	if header := armQuotaHeaders[h.scope]; header != "" {
		return "Azure ARM read held by " + header + " until " + h.until.Format(time.RFC3339Nano)
	}
	return "Azure ARM read held for this operation and resource until " + h.until.Format(time.RFC3339Nano)
}

func (c *armReadControl) hold(r armReadRequest, now time.Time) armReadHold {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.held(r, now)
}

func (c *armReadControl) held(r armReadRequest, now time.Time) armReadHold {
	var result armReadHold
	if len(c.holds) == 0 {
		return result
	}
	for i, key := range r.keys() {
		if key.scope != armReadScope(i) {
			continue
		}
		until := c.holds[key].until
		var overlapping time.Time
		switch {
		case key.region != "":
			// A hold from an unknown location overlaps all known buckets.
			regionless := key
			regionless.region = ""
			overlapping = c.holds[regionless].until
		case r.operation != armListMetricDefinitions &&
			(key.scope == armSubscriptionProviderRead || key.scope == armSubscriptionProviderList):
			// A request without a Storage location can use any known bucket.
			overlapping = c.holds[key.knownRegionSummary()].until
		}
		if overlapping.After(until) {
			until = overlapping
		}
		if now.Before(until) && until.After(result.until) {
			result = armReadHold{scope: key.scope, until: until}
		}
	}
	return result
}

func (c *armReadControl) admit(r armReadRequest, now time.Time) (uint64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hold := c.held(r, now); !hold.until.IsZero() {
		return 0, &hold
	}
	c.lastRead++
	return c.lastRead, nil
}

func (c *armReadControl) receive(r armReadRequest, admitted uint64, resp *http.Response, now time.Time) {
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusTooManyRequests {
		return
	}
	until := retryAfterTime(resp.Header, now)
	c.mu.Lock()
	defer c.mu.Unlock()

	keys := r.keys()
	throttled := resp.StatusCode == http.StatusTooManyRequests
	scoped := false
	for i, header := range armQuotaHeaders {
		if header == "" || keys[i].scope != armReadScope(i) || !armQuotaExhausted(resp.Header, header) {
			continue
		}
		scoped = true
		// A successful read may be the last token in a refillable bucket. Wait
		// only when Azure provides a future deadline with that quota evidence.
		if throttled || now.Before(until) {
			c.record(keys[i], admitted, now, until)
		}
	}
	if throttled {
		if !scoped {
			c.record(keys[armExactRead], admitted, now, until)
		}
		return
	}
	for i, key := range keys {
		if key.scope == armReadScope(i) && !armQuotaExhausted(resp.Header, armQuotaHeaders[i]) {
			c.clearBackoff(key, admitted)
		}
	}
}

func armQuotaExhausted(headers http.Header, name string) bool {
	value, err := strconv.ParseUint(strings.TrimSpace(headers.Get(name)), 10, 64)
	return err == nil && value == 0
}

func (c *armReadControl) record(key armReadKey, admitted uint64, now, until time.Time) {
	hold := c.holds[key]
	if !now.Before(until) {
		// Several reads may already be in flight when the first 429 starts a
		// cooldown. Without a future server deadline, their replies must not
		// lengthen the same fallback streak.
		if admitted <= hold.suppressFallbackThrough {
			return
		}
		hold.backoff = min(maxServiceBackoff, max(initialServiceBackoff, 2*hold.backoff))
		until = now.Add(hold.backoff)
	}
	if !until.After(hold.until) {
		return
	}
	hold.until = until
	hold.suppressFallbackThrough = c.lastRead
	if c.holds == nil {
		c.holds = make(map[armReadKey]armReadState)
	}
	c.holds[key] = hold
	if key.region != "" {
		// Deadlines only increase until expiry. Track the latest here so
		// admission for an unknown location doesn't scan the known regions.
		summary := key.knownRegionSummary()
		if until.After(c.holds[summary].until) {
			c.holds[summary] = armReadState{until: until}
		}
	}
}

func (c *armReadControl) clearBackoff(key armReadKey, admitted uint64) {
	if hold := c.holds[key]; hold.backoff != 0 && admitted > hold.suppressFallbackThrough {
		// Reset the streak while keeping the cutoff from the last throttle.
		// Another read admitted after that cutoff can still observe exhaustion.
		hold.backoff = 0
		c.holds[key] = hold
	}
}

func (c *armReadControl) expire(now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, hold := range c.holds {
		if !now.Before(hold.until.Add(serviceBackoffRetention)) {
			delete(c.holds, key)
		}
	}
}

func armThrottled(err error) bool {
	var response *azcore.ResponseError
	return errors.As(err, &response) && response.StatusCode == http.StatusTooManyRequests
}
