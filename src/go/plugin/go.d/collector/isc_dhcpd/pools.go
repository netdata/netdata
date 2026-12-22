// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

// ipPool is a configured address pool with the counts of the last lease file read.
type ipPool struct {
	addresses    *iprange.Pool
	gauges       poolGauges
	activeLeases int64
	utilization  int64 // hundredths of a percent
}

func newPools(configs []PoolConfig, metrics collectorMetrics) ([]ipPool, error) {
	var pools []ipPool
	namesByChartID := make(map[string]string, len(configs))

	for _, cfg := range configs {
		ranges, err := iprange.ParseRanges(cfg.Networks)
		if err != nil {
			return nil, fmt.Errorf("pool %q: networks: %w", cfg.Name, err)
		}
		if len(ranges) == 0 {
			continue
		}

		if strings.ContainsFunc(cfg.Name, isUnsupportedSpace) {
			return nil, fmt.Errorf("pool %q: name contains a tab or a line break", cfg.Name)
		}

		// The name as the Agent stores it. Two pools with the same chart ID would have their values added together.
		name := netdataapi.SanitizeWireValue(cfg.Name)
		id := poolChartID(name)
		if other, ok := namesByChartID[id]; ok {
			return nil, fmt.Errorf("pool names %q and %q produce the same chart ID", other, cfg.Name)
		}
		namesByChartID[id] = cfg.Name

		pools = append(pools, ipPool{
			addresses: iprange.NewPool(ranges...),
			gauges:    metrics.newPoolGauges(name),
		})
	}

	return pools, nil
}

func isUnsupportedSpace(r rune) bool {
	return r != ' ' && unicode.IsSpace(r)
}

// poolChartID mirrors how the chart engine writes a label value into a chart ID (chartengine/identity.go).
func poolChartID(name string) string {
	return strings.NewReplacer(" ", "_", ".", "_").Replace(name)
}

// utilizationPercent returns zero for a pool size that does not fit in int64, such as an IPv6 /64.
func (p *ipPool) utilizationPercent() float64 {
	size := p.addresses.Size()
	if size.Sign() == 0 || !size.IsInt64() {
		return 0
	}
	return float64(p.activeLeases) / float64(size.Int64()) * 100
}
