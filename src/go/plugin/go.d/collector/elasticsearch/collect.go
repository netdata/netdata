// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathLocalNodeStats = "/_nodes/_local/stats"
	urlPathNodesStats     = "/_nodes/stats"
	urlPathIndicesStats   = "/_cat/indices"
	urlPathClusterHealth  = "/_cluster/health"
	urlPathClusterStats   = "/_cluster/stats"
)

func (c *Collector) collect(ctx context.Context) (*esMetrics, error) {
	if c.clusterName == "" {
		name, err := c.getClusterName(ctx)
		if err != nil {
			return nil, fmt.Errorf("get cluster name: %w", err)
		}
		c.clusterName = name
		c.clusterLabels = c.metrics.meter.LabelSet(metrix.Label{Key: "cluster_name", Value: name})
	}

	var ms esMetrics
	var wg sync.WaitGroup
	// Each request owns one field. Never publish a partially decoded response.
	if c.DoNodeStats {
		wg.Go(func() {
			path := urlPathLocalNodeStats
			if c.ClusterMode {
				path = urlPathNodesStats
			}
			var stats esNodesStats
			if c.scrape(ctx, path, &stats) {
				maps.DeleteFunc(stats.Nodes, func(_ string, n *esNodeStats) bool { return n == nil })
				if len(stats.Nodes) > 0 {
					ms.NodesStats = &stats
				}
			}
		})
	}
	if c.DoClusterHealth {
		wg.Go(func() {
			var health *esClusterHealth
			if c.scrape(ctx, urlPathClusterHealth, &health) {
				ms.ClusterHealth = health
			}
		})
	}
	if c.DoClusterStats {
		wg.Go(func() {
			var stats *esClusterStats
			if c.scrape(ctx, urlPathClusterStats, &stats) {
				ms.ClusterStats = stats
			}
		})
	}
	if !c.ClusterMode && c.DoIndicesStats {
		wg.Go(func() {
			var indices []esIndexStats
			if c.scrape(ctx, urlPathIndicesStats, &indices) {
				ms.LocalIndicesStats = slices.DeleteFunc(indices, func(v esIndexStats) bool { return strings.HasPrefix(v.Index, ".") })
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ms.empty() {
		return nil, errors.New("no metrics collected from the enabled Elasticsearch APIs")
	}
	return &ms, nil
}

func (c *Collector) scrape(ctx context.Context, path string, dst any) bool {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err == nil {
		if path == urlPathIndicesStats {
			req.URL.RawQuery = "local=true&format=json"
		}
		err = web.DoHTTP(c.httpClient).RequestJSON(req, dst)
	}
	if err != nil {
		if ctx.Err() == nil {
			c.Limit("elasticsearch:"+path, 1, time.Hour).Warningf("request %s: %v", path, err)
		}
		return false
	}
	return true
}

func (c *Collector) getClusterName(ctx context.Context) (string, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return "", err
	}

	var info struct {
		ClusterName string `json:"cluster_name"`
	}
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &info); err != nil {
		return "", err
	}

	if info.ClusterName == "" {
		return "", errors.New("empty cluster name")
	}

	return info.ClusterName, nil
}

// Detection and collection both discover charts. As in V1, only a nonempty
// inventory replaces the previous one. A failed or empty response means gaps.
func (c *Collector) updateInventory(ms *esMetrics) {
	c.seenHealth = c.seenHealth || ms.ClusterHealth != nil
	c.seenStats = c.seenStats || ms.ClusterStats != nil
	cluster := metrix.Label{Key: "cluster_name", Value: c.clusterName}
	if ms.NodesStats != nil {
		nodes := make(map[string]metrix.LabelSet, len(ms.NodesStats.Nodes))
		for id, node := range ms.NodesStats.Nodes {
			labels, ok := c.nodes[id]
			if !ok {
				labels = c.metrics.meter.LabelSet(cluster,
					metrix.Label{Key: "node_id", Value: id},
					metrix.Label{Key: "node_name", Value: node.Name},
					metrix.Label{Key: "host", Value: node.Host})
			}
			nodes[id] = labels
		}
		c.nodes = nodes
	}
	if len(ms.LocalIndicesStats) > 0 {
		indices := make(map[string]metrix.LabelSet, len(ms.LocalIndicesStats))
		for _, idx := range ms.LocalIndicesStats {
			labels, ok := c.indices[idx.Index]
			if !ok {
				labels = c.metrics.meter.LabelSet(cluster, metrix.Label{Key: "index", Value: idx.Index})
			}
			indices[idx.Index] = labels
		}
		c.indices = indices
	}
}
