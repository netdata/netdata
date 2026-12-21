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

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathLocalNodeStats = "/_nodes/_local/stats"
	urlPathNodesStats     = "/_nodes/stats"
	urlPathIndicesStats   = "/_cat/indices"
	urlPathClusterHealth  = "/_cluster/health"
	urlPathClusterStats   = "/_cluster/stats"

	// indicesStatsQuery asks for every index of the cluster, as JSON with sizes in bytes. local=true answers from the
	// cluster state of the node in url instead of asking the elected master.
	indicesStatsQuery = "local=true&format=json&bytes=b"
)

func (c *Collector) collect(ctx context.Context) (*esStats, error) {
	if err := c.ensureClusterName(ctx); err != nil {
		return nil, err
	}
	stats := c.fetchStats(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if stats.empty() {
		return nil, errors.New("no metrics collected from the enabled Elasticsearch APIs")
	}
	return stats, nil
}

// ensureClusterName reads the cluster name once per job: every chart has it as a label.
func (c *Collector) ensureClusterName(ctx context.Context) error {
	if c.inventory.clusterName != "" {
		return nil
	}
	name, err := c.fetchClusterName(ctx)
	if err != nil {
		return fmt.Errorf("get cluster name: %w", err)
	}
	c.inventory.setCluster(c.metrics.meter, name)
	return nil
}

func (c *Collector) fetchClusterName(ctx context.Context) (string, error) {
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

// fetchStats sends the enabled requests concurrently. Each request owns one field of the result, which stays empty
// when the request fails, so a partly decoded reply is never written.
func (c *Collector) fetchStats(ctx context.Context) *esStats {
	var stats esStats
	var wg sync.WaitGroup
	if c.CollectNodeStats {
		wg.Go(func() { stats.nodes = c.fetchNodeStats(ctx) })
	}
	if c.CollectClusterHealth {
		wg.Go(func() { stats.clusterHealth = c.fetchClusterHealth(ctx) })
	}
	if c.CollectClusterStats {
		wg.Go(func() { stats.clusterStats = c.fetchClusterStats(ctx) })
	}
	if c.collectIndicesStats() {
		wg.Go(func() { stats.indices = c.fetchIndicesStats(ctx) })
	}
	wg.Wait()
	return &stats
}

// fetchNodeStats returns the statistics of the local node, or of every node in cluster mode, by node ID.
func (c *Collector) fetchNodeStats(ctx context.Context) map[string]*esNodeStats {
	path := urlPathLocalNodeStats
	if c.ClusterMode {
		path = urlPathNodesStats
	}
	var resp esNodesStats
	if !c.getJSON(ctx, path, "", &resp) {
		return nil
	}
	maps.DeleteFunc(resp.Nodes, func(_ string, node *esNodeStats) bool { return node == nil })
	return resp.Nodes
}

func (c *Collector) fetchClusterHealth(ctx context.Context) *esClusterHealth {
	var health *esClusterHealth
	if !c.getJSON(ctx, urlPathClusterHealth, "", &health) {
		return nil
	}
	return health
}

func (c *Collector) fetchClusterStats(ctx context.Context) *esClusterStats {
	var stats *esClusterStats
	if !c.getJSON(ctx, urlPathClusterStats, "", &stats) {
		return nil
	}
	return stats
}

// fetchIndicesStats returns the statistics of the indices, without those whose names start with a dot: system and
// internal indices, and the backing indices of data streams.
func (c *Collector) fetchIndicesStats(ctx context.Context) []esIndexStats {
	var indices []esIndexStats
	if !c.getJSON(ctx, urlPathIndicesStats, indicesStatsQuery, &indices) {
		return nil
	}
	return slices.DeleteFunc(indices, func(idx esIndexStats) bool { return strings.HasPrefix(idx.Index, ".") })
}

// getJSON decodes the reply to a GET of path into dst and reports whether the request succeeded. Failures are logged
// once an hour per path, except those of a cancelled poll.
func (c *Collector) getJSON(ctx context.Context, path, rawQuery string, dst any) bool {
	err := c.requestJSON(ctx, path, rawQuery, dst)
	if err != nil && ctx.Err() == nil {
		c.Limit("elasticsearch:"+path, 1, time.Hour).Warningf("request %s: %v", path, err)
	}
	return err == nil
}

// requestJSON sends a GET of path, relative to the job URL. A nonempty rawQuery replaces the query of the job URL.
func (c *Collector) requestJSON(ctx context.Context, path, rawQuery string, dst any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err != nil {
		return err
	}
	if rawQuery != "" {
		req.URL.RawQuery = rawQuery
	}
	return web.DoHTTP(c.httpClient).RequestJSON(req, dst)
}
