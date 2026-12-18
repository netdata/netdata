// SPDX-License-Identifier: GPL-3.0-or-later

package couchbase

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const urlPathBucketsStats = "/pools/default/buckets"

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

func (c *Collector) fetchBuckets(ctx context.Context) ([]bucket, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathBucketsStats)
	if err != nil {
		return nil, fmt.Errorf("create Couchbase buckets request: %w", err)
	}
	req.URL.RawQuery = "skipMap=true"

	var buckets []bucket
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &buckets); err != nil {
		return nil, fmt.Errorf("fetch Couchbase buckets: %w", err)
	}
	if len(buckets) == 0 {
		return nil, errors.New("no metrics collected")
	}
	for _, b := range buckets {
		if strings.TrimSpace(b.Name) == "" {
			return nil, errors.New("Couchbase bucket without a name")
		}
	}
	return buckets, nil
}
