// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// https://docs.ipfs.tech/reference/kubo/rpc/
const (
	urlPathStatsBandwidth = "/api/v0/stats/bw"
	urlPathSwarmPeers     = "/api/v0/swarm/peers"
	urlPathStatsRepo      = "/api/v0/stats/repo"
	urlPathPinLs          = "/api/v0/pin/ls"
)

const pinTypeRecursive = "recursive"

type bandwidthStats struct {
	TotalIn  int64    `json:"TotalIn"`
	TotalOut int64    `json:"TotalOut"`
	RateIn   *float64 `json:"RateIn"`
	RateOut  *float64 `json:"RateOut"`
}

type repoStats struct {
	RepoSize uint64 `json:"RepoSize"`
	// StorageMax is the largest uint64 when the repository has no size limit.
	StorageMax uint64 `json:"StorageMax"`
	NumObjects uint64 `json:"NumObjects"`
}

type pinStats struct {
	total     int
	recursive int
}

func (c *Collector) queryBandwidth(ctx context.Context) (*bandwidthStats, error) {
	var stats bandwidthStats
	if err := c.query(ctx, urlPathStatsBandwidth, &stats); err != nil {
		return nil, err
	}
	if stats.RateIn == nil || stats.RateOut == nil {
		return nil, errors.New("unexpected response: the bandwidth statistics have no RateIn or RateOut")
	}
	return &stats, nil
}

// queryPeerCount counts the open connections: a peer connected over two addresses counts twice.
func (c *Collector) queryPeerCount(ctx context.Context) (int, error) {
	var resp struct {
		Peers []json.RawMessage `json:"Peers"`
	}
	if err := c.query(ctx, urlPathSwarmPeers, &resp); err != nil {
		return 0, err
	}
	return len(resp.Peers), nil
}

func (c *Collector) queryRepo(ctx context.Context) (*repoStats, error) {
	var stats repoStats
	if err := c.query(ctx, urlPathStatsRepo, &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}

func (c *Collector) queryPins(ctx context.Context) (*pinStats, error) {
	var resp struct {
		Keys map[string]struct {
			Type string `json:"Type"`
		} `json:"Keys"`
	}
	if err := c.query(ctx, urlPathPinLs, &resp); err != nil {
		return nil, err
	}

	stats := pinStats{
		total: len(resp.Keys),
	}
	for _, pin := range resp.Keys {
		if pin.Type == pinTypeRecursive {
			stats.recursive++
		}
	}
	return &stats, nil
}

func (c *Collector) query(ctx context.Context, urlPath string, dst any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPath)
	if err != nil {
		return err
	}
	return web.DoHTTP(c.httpClient).RequestJSON(req, dst)
}
