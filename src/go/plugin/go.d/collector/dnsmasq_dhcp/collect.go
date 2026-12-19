// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"math/big"
	"net/netip"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

const parseConfigEvery = time.Minute

// Check primes the same snapshot used by Collect, without writing outside a store cycle.
func (c *Collector) refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	f, err := os.Open(c.LeasesPath)
	if err != nil {
		return fmt.Errorf("open leases: %w", err)
	}
	defer func() { _ = f.Close() }()

	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat leases: %w", err)
	}

	now := time.Now()
	if now.Sub(c.parseConfigTime) > parseConfigEvery {
		ranges, hosts := c.parseDnsmasqDHCPConfiguration()
		c.updateConfig(ranges, hosts)
		c.parseConfigTime = now
	}

	if c.leasesModTime.Equal(fi.ModTime()) {
		return ctx.Err()
	}

	leases, err := findLeases(ctx, f)
	if err != nil {
		return fmt.Errorf("read leases: %w", err)
	}
	c.countAllocations(leases)
	c.leasesModTime = fi.ModTime()
	return ctx.Err()
}

func (c *Collector) updateConfig(ranges []iprange.Range, hosts []netip.Addr) {
	sameRanges := slices.EqualFunc(c.ranges, ranges, func(prev rangeStats, next iprange.Range) bool {
		return prev.network.Start() == next.Start() && prev.network.End() == next.End()
	})
	if sameRanges && slices.Equal(c.hosts, hosts) {
		return
	}

	// Either the first matching range or a static allocation may have changed.
	c.leasesModTime = time.Time{}
	if !sameRanges {
		meter := c.store.Write().SnapshotMeter("")
		c.ranges = make([]rangeStats, len(ranges))
		c.ipv6Ranges = 0
		for i, r := range ranges {
			c.ranges[i] = newRangeStats(meter, r)
			if r.Family() == iprange.V6Family {
				c.ipv6Ranges++
			}
		}
	}

	c.hosts = hosts
	c.ipv6Hosts = 0
	for _, addr := range hosts {
		if addr.Is6() {
			c.ipv6Hosts++
		}
	}
}

func (c *Collector) countAllocations(leases []netip.Addr) {
	for i := range c.ranges {
		c.ranges[i].allocated = 0
	}

	for _, addrs := range [][]netip.Addr{leases, c.hosts} {
		for _, addr := range addrs {
			for i := range c.ranges {
				if c.ranges[i].network.Contains(addr) {
					c.ranges[i].allocated++
					break
				}
			}
		}
	}

	for i := range c.ranges {
		r := &c.ranges[i]
		r.utilization = math.Round(calcPercent(r.allocated, r.network.Size()))
	}
}

func findLeases(ctx context.Context, r io.Reader) ([]netip.Addr, error) {
	/*
		1560300536 08:00:27:61:3c:ee 2.2.2.3 debian8 *
		duid 00:01:00:01:24:90:cf:5b:08:00:27:61:2e:2c
		1560300414 660684014 1234::20b * 00:01:00:01:24:90:cf:a3:08:00:27:61:3c:ee
	*/
	var addrs []netip.Addr
	s := bufio.NewScanner(r)

	for s.Scan() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		parts := strings.Fields(s.Text())
		if len(parts) != 5 {
			continue
		}

		addr, err := netip.ParseAddr(parts[2])
		if err != nil {
			continue
		}
		addrs = append(addrs, addr)
	}

	return addrs, s.Err()
}

func calcPercent(ips int64, hosts *big.Int) float64 {
	h := hosts.Int64()
	if ips == 0 || h == 0 || !hosts.IsInt64() {
		return 0
	}
	return float64(ips) * 100 / float64(h)
}
