// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathBuckets = "/pools/default/buckets"
	// skipMap=true leaves out the vBucket maps, which the collector does not use.
	urlQueryBuckets = "skipMap=true"
)

type bucket struct {
	Name       string     `json:"name"`
	BasicStats basicStats `json:"basicStats"`
}

type basicStats struct {
	QuotaPercentUsed       float64 `json:"quotaPercentUsed"`
	OpsPerSec              float64 `json:"opsPerSec"`
	DiskFetches            float64 `json:"diskFetches"`
	ItemCount              float64 `json:"itemCount"`
	DiskUsed               float64 `json:"diskUsed"`
	DataUsed               float64 `json:"dataUsed"`
	MemUsed                float64 `json:"memUsed"`
	VbActiveNumNonResident float64 `json:"vbActiveNumNonResident"`
}

// fetchBuckets returns the buckets of the cluster. A cluster without buckets is an error: there is nothing to chart.
func (c *Collector) fetchBuckets(ctx context.Context) ([]bucket, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathBuckets)
	if err != nil {
		return nil, fmt.Errorf("create Couchbase buckets request: %w", err)
	}
	req.URL.RawQuery = urlQueryBuckets

	var buckets []bucket
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &buckets); err != nil {
		return nil, fmt.Errorf("fetch Couchbase buckets: %w", err)
	}
	if len(buckets) == 0 {
		return nil, errors.New("Couchbase reports no buckets")
	}
	for _, b := range buckets {
		if strings.TrimSpace(b.Name) == "" {
			return nil, errors.New("Couchbase bucket without a name")
		}
	}
	return buckets, nil
}
