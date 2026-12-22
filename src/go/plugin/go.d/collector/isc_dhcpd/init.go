// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

type ipPool struct {
	addresses    *iprange.Pool
	metrics      poolMetrics
	activeLeases int64
	utilization  int64 // hundredths of a percent
}

func (c *Collector) initPools() ([]ipPool, error) {
	var pools []ipPool
	seen := make(map[string]int)

	for i, cfg := range c.Pools {
		ranges, err := iprange.ParseRanges(cfg.Networks)
		if err != nil {
			return nil, fmt.Errorf("parse pools[%d]->pool.networks: %w", i+1, err)
		}
		if len(ranges) == 0 {
			continue
		}

		name, id := poolChartIdentity(cfg.Name)
		if strings.IndexFunc(cfg.Name, invalidPoolSpace) >= 0 {
			return nil, fmt.Errorf("pools[%d] name contains invalid whitespace", i+1)
		}
		if prev, ok := seen[id]; ok {
			return nil, fmt.Errorf("pools[%d] and pools[%d] produce the same chart ID", prev, i+1)
		}
		seen[id] = i + 1
		pools = append(pools, ipPool{
			addresses: iprange.NewPool(ranges...),
			metrics:   c.metrics.newPoolMetrics(name),
		})
	}
	return pools, nil
}
