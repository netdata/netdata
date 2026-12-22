// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathStatsBandwidth = "/api/v0/stats/bw"
	urlPathSwarmPeers     = "/api/v0/swarm/peers"
	urlPathStatsRepo      = "/api/v0/stats/repo"
	urlPathPinLs          = "/api/v0/pin/ls"
)

type ipfsStats struct {
	bandwidth bandwidthStats
	peers     int
	repo      *repoStats
	pins      *pinList
}

type bandwidthStats struct {
	TotalIn  int64    `json:"TotalIn"`
	TotalOut int64    `json:"TotalOut"`
	RateIn   *float64 `json:"RateIn"`
	RateOut  *float64 `json:"RateOut"`
}

type repoStats struct {
	RepoSize   int64 `json:"RepoSize"`
	StorageMax int64 `json:"StorageMax"`
	NumObjects int64 `json:"NumObjects"`
}

type pinList struct {
	Keys map[string]struct {
		Type string `json:"Type"`
	} `json:"Keys"`
}

// Detection and collection both require every enabled RPC to succeed.
func (c *Collector) collect(ctx context.Context) (*ipfsStats, error) {
	var stats ipfsStats
	if err := c.query(ctx, urlPathStatsBandwidth, &stats.bandwidth); err != nil {
		return nil, err
	}
	if stats.bandwidth.RateIn == nil || stats.bandwidth.RateOut == nil {
		return nil, errors.New("unexpected response: not ipfs data")
	}

	var swarm struct {
		Peers []json.RawMessage `json:"Peers"`
	}
	if err := c.query(ctx, urlPathSwarmPeers, &swarm); err != nil {
		return nil, err
	}
	stats.peers = len(swarm.Peers)

	if c.QueryRepoApi {
		stats.repo = &repoStats{}
		if err := c.query(ctx, urlPathStatsRepo, stats.repo); err != nil {
			return nil, err
		}
	}
	if c.QueryPinApi {
		stats.pins = &pinList{}
		if err := c.query(ctx, urlPathPinLs, stats.pins); err != nil {
			return nil, err
		}
	}
	return &stats, nil
}

func (c *Collector) query(ctx context.Context, path string, dst any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)
	if err != nil {
		return err
	}
	return web.DoHTTP(c.httpClient).RequestJSON(req, dst)
}
