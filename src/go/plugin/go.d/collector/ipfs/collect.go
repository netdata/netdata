// SPDX-License-Identifier: GPL-3.0-or-later

package ipfs

import "context"

// nodeStats is one reading of the IPFS node. The repo and pins are nil when their queries are disabled.
type nodeStats struct {
	bandwidth *bandwidthStats
	peers     int
	repo      *repoStats
	pins      *pinStats
}

// queryNode requires every enabled query to succeed.
func (c *Collector) queryNode(ctx context.Context) (*nodeStats, error) {
	var stats nodeStats
	var err error

	if stats.bandwidth, err = c.queryBandwidth(ctx); err != nil {
		return nil, err
	}
	if stats.peers, err = c.queryPeerCount(ctx); err != nil {
		return nil, err
	}
	if c.QueryRepoAPI {
		if stats.repo, err = c.queryRepo(ctx); err != nil {
			return nil, err
		}
	}
	if c.QueryPinAPI {
		if stats.pins, err = c.queryPins(ctx); err != nil {
			return nil, err
		}
	}
	return &stats, nil
}
