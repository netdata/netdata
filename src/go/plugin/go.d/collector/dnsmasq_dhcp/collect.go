// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package dnsmasq_dhcp

import (
	"context"
	"fmt"
	"math"
	"math/big"
	"net/netip"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/iprange"
)

const (
	// configRereadInterval is how often the Dnsmasq configuration is read again to find changed ranges and static
	// hosts.
	configRereadInterval = time.Minute
	// leaseFileSettleTime is how long the lease file must stay unmodified before its count is kept for reuse. It
	// covers the coarsest file modification times, 2 seconds on FAT.
	leaseFileSettleTime = 2 * time.Second
)

// dhcpRange is a dynamic address range of the Dnsmasq configuration with its allocation count.
type dhcpRange struct {
	addresses   iprange.Range
	allocated   int64   // leased or static addresses in the range, each counted once, in the first range that contains it
	utilization float64 // allocated as a whole percentage of the range size
	gauges      rangeGauges
}

// check reads the files as collect does, so that the first collection finds the ranges and counts ready. A missing
// lease file fails here rather than in Init, so that autodetection_retry retries it.
func (c *Collector) check(ctx context.Context) error {
	return c.refresh(ctx)
}

func (c *Collector) collect(ctx context.Context) error {
	if err := c.refresh(ctx); err != nil {
		return err
	}

	c.writeMetrics()

	return nil
}

// refresh brings the ranges, static hosts and allocation counts up to date. The lease file is read again when its
// modification time, its size or the configuration changes, and on every refresh while it has changed recently.
func (c *Collector) refresh(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	now := time.Now()
	f, fi, err := openRegularFile(c.LeasesPath)
	if err != nil {
		return fmt.Errorf("read lease file: %w", err)
	}
	defer func() { _ = f.Close() }()

	c.rereadConfigWhenDue(now)

	if c.countedModTime.Equal(fi.ModTime()) && c.countedSize == fi.Size() {
		return ctx.Err()
	}

	leases, err := readLeases(ctx, f)
	if err != nil {
		return fmt.Errorf("read lease file: %w", err)
	}
	c.countAllocations(leases)

	// Dnsmasq rewrites the lease file in place: it truncates the file, then writes it again. A read that overlaps a
	// rewrite counts other content than the file ends up with, and the rewritten file can keep the modification time
	// and size seen before the read, because file modification times are coarse. The count is kept for reuse only
	// when the file has not changed for leaseFileSettleTime, so that any later write gives it a later modification
	// time.
	c.countedModTime, c.countedSize = time.Time{}, 0
	if now.Sub(fi.ModTime()) > leaseFileSettleTime {
		c.countedModTime, c.countedSize = fi.ModTime(), fi.Size()
	}

	return ctx.Err()
}

func (c *Collector) rereadConfigWhenDue(now time.Time) {
	if now.Sub(c.configReadAt) <= configRereadInterval {
		return
	}
	c.applyDHCPConfig(c.readDHCPConfig())
	c.configReadAt = now
}

// applyDHCPConfig keeps the ranges and their gauges while they stay the same. Any change of ranges or static hosts
// can move an address to another range, so it also makes the next refresh count again.
func (c *Collector) applyDHCPConfig(ranges []iprange.Range, hosts []netip.Addr) {
	sameRanges := slices.EqualFunc(c.ranges, ranges, func(current dhcpRange, next iprange.Range) bool {
		return current.addresses.Start() == next.Start() && current.addresses.End() == next.End()
	})
	if sameRanges && slices.Equal(c.hosts, hosts) {
		return
	}

	c.countedModTime = time.Time{}

	if !sameRanges {
		c.ranges = make([]dhcpRange, len(ranges))
		c.ipv6Ranges = 0
		for i, r := range ranges {
			c.ranges[i] = dhcpRange{
				addresses: r,
				gauges:    c.metrics.newRangeGauges(r),
			}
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

// countAllocations counts every address once, whether it has a lease, a static host (dhcp-host) or both: Dnsmasq
// also writes a lease line for a static host that is online.
func (c *Collector) countAllocations(leases []netip.Addr) {
	for i := range c.ranges {
		c.ranges[i].allocated = 0
	}

	counted := make(map[netip.Addr]bool, len(leases)+len(c.hosts))
	for _, addrs := range [][]netip.Addr{leases, c.hosts} {
		for _, addr := range addrs {
			if counted[addr] {
				continue
			}
			counted[addr] = true

			if i := c.firstRangeContaining(addr); i >= 0 {
				c.ranges[i].allocated++
			}
		}
	}

	for i := range c.ranges {
		r := &c.ranges[i]
		r.utilization = math.Round(percentOf(r.allocated, r.addresses.Size()))
	}
}

func (c *Collector) firstRangeContaining(addr netip.Addr) int {
	return slices.IndexFunc(c.ranges, func(r dhcpRange) bool { return r.addresses.Contains(addr) })
}

// percentOf returns zero for a size that does not fit in int64, as V1 did.
func percentOf(allocated int64, size *big.Int) float64 {
	if allocated == 0 || !size.IsInt64() || size.Int64() == 0 {
		return 0
	}
	return float64(allocated) * 100 / float64(size.Int64())
}
