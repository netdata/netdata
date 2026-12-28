// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly

package isc_dhcpd

import (
	"context"
	"fmt"
	"os"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := c.refreshCounts(ctx); err != nil {
		return err
	}

	c.writeMetrics()

	return nil
}

// refreshCounts counts the active leases again when the lease file has changed since the last count.
func (c *Collector) refreshCounts(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	fi, err := os.Stat(c.LeasesPath)
	if err != nil {
		return fmt.Errorf("read lease file: %w", err)
	}
	if c.countedFile != nil && isUnchanged(c.countedFile, fi) {
		return nil
	}

	leases, err := parseDHCPdLeasesFile(c.LeasesPath)
	if err != nil {
		return fmt.Errorf("read lease file: %w", err)
	}

	c.countActiveLeases(leases)
	c.countedFile = fi

	c.Debugf("counted %d active of %d leases in '%s'", c.activeLeases, len(leases), c.LeasesPath)

	return nil
}

// isUnchanged also compares the size and the identity of the file, because file modification times are coarse: dhcpd
// appends every lease update to the file, and from time to time replaces it with a new file of the current leases.
func isUnchanged(counted, current os.FileInfo) bool {
	return counted.ModTime().Equal(current.ModTime()) &&
		counted.Size() == current.Size() &&
		os.SameFile(counted, current)
}

// countActiveLeases counts a lease in every pool that contains its address, and in the total also when no pool does.
func (c *Collector) countActiveLeases(leases []leaseEntry) {
	c.activeLeases = 0
	for i := range c.pools {
		c.pools[i].activeLeases = 0
	}

	for _, l := range leases {
		if l.bindingState != "active" {
			continue
		}
		c.activeLeases++
		for i := range c.pools {
			if c.pools[i].addresses.Contains(l.addr) {
				c.pools[i].activeLeases++
			}
		}
	}

	for i := range c.pools {
		p := &c.pools[i]
		p.utilization = int64(p.utilizationPercent() * 100)
	}
}
