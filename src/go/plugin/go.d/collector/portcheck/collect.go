// SPDX-License-Identifier: GPL-3.0-or-later

package portcheck

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"
)

// checkPorts checks every port once. It fails when no port has a result.
func (c *Collector) checkPorts(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	var wg sync.WaitGroup
	for _, p := range c.tcpPorts {
		wg.Go(func() { c.checkTCPPort(p) })
	}
	if !c.udpDisabled {
		for _, p := range c.udpPorts {
			wg.Go(func() { c.checkUDPPort(p) })
		}
	}
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return err
	}

	if !c.udpDisabled {
		c.handleUDPErrors()
	}

	// A TCP check always has a result.
	if len(c.tcpPorts) == 0 && !slices.ContainsFunc(c.udpPorts, (*udpPort).hasResult) {
		return fmt.Errorf("no UDP port could be checked: %w", c.udpPorts[0].err)
	}

	return nil
}

// handleUDPErrors logs why UDP ports have no result, and disables UDP checks when they can never have one.
func (c *Collector) handleUDPErrors() {
	for _, p := range c.udpPorts {
		if isICMPNotPermitted(p.err) {
			c.disableUDPChecks(p.err)
			return
		}
	}

	for _, p := range c.udpPorts {
		if p.err != nil {
			c.Limit("portcheck:udp", 1, time.Hour).Warningf("UDP port check failed for '%s': %v", p.address, p.err)
		}
	}
}

func (c *Collector) disableUDPChecks(err error) {
	c.Warningf("disabling UDP checks for '%s': %v", c.Host, err)

	c.udpDisabled = true
	for _, p := range c.udpPorts {
		p.err = err
	}
}
