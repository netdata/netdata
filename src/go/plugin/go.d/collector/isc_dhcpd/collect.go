// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"context"
	"fmt"
	"os"
)

// dhcpd appends lease updates and periodically replaces the whole database.
// Check and Collect share the counts from the last complete read.
func (c *Collector) refreshLeases(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, err := os.Stat(c.LeasesPath)
	if err != nil {
		return fmt.Errorf("stat lease database: %w", err)
	}
	prev := c.leasesFile
	if prev != nil && prev.ModTime().Equal(fi.ModTime()) && prev.Size() == fi.Size() && os.SameFile(prev, fi) {
		return ctx.Err()
	}

	c.leasesFile = nil
	leases, err := parseDHCPdLeasesFile(c.LeasesPath)
	if err != nil {
		return fmt.Errorf("read lease database: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Filter only after parsing: the last declaration for an address wins, even if inactive.
	active := removeInactiveLeases(leases)
	c.Debugf("found total/active %d/%d leases ('%s')", len(leases), len(active), c.LeasesPath)

	c.activeLeases = len(active)
	for i := range c.pools {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.pools[i].updateUsage(active)
	}
	c.leasesFile = fi
	return ctx.Err()
}

func (pool *ipPool) updateUsage(leases []leaseEntry) {
	pool.activeLeases = 0
	for _, l := range leases {
		if pool.addresses.Contains(l.addr) {
			pool.activeLeases++
		}
	}
	pool.utilization = int64(pool.utilizationPercent() * 100)
}

func (pool *ipPool) utilizationPercent() float64 {
	size := pool.addresses.Size()
	if pool.activeLeases == 0 || !size.IsInt64() {
		return 0
	}
	if size.Int64() == 0 {
		return 100
	}
	return float64(pool.activeLeases) / float64(size.Int64()) * 100
}

func removeInactiveLeases(leases []leaseEntry) (active []leaseEntry) {
	active = leases[:0]
	for _, l := range leases {
		if l.bindingState == "active" {
			active = append(active, l)
		}
	}
	return active
}
