// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"context"
	"errors"
	"fmt"
)

// check succeeds when ntpd reports at least one usable system or peer variable. It writes no metrics, and the
// first collection reads the peers it discovers.
func (c *Collector) check(ctx context.Context) error {
	system, err := c.readSystem(ctx)
	if err != nil {
		return err
	}

	if c.CollectPeers {
		if err := c.discoverPeersIfDue(ctx); err != nil {
			return err
		}
		// Usable system variables confirm the daemon without reading its peers.
		if !system.measured() {
			c.readPeers(ctx)
		}
	}

	return c.requireReadings(ctx, system)
}

func (c *Collector) collect(ctx context.Context) error {
	system, err := c.readSystem(ctx)
	if err != nil {
		return err
	}

	if c.CollectPeers {
		if err := c.discoverPeersIfDue(ctx); err != nil {
			return err
		}
		c.readPeers(ctx)
	}

	if err := c.requireReadings(ctx, system); err != nil {
		return err
	}

	c.writeMetrics(system)

	return nil
}

func (c *Collector) readSystem(ctx context.Context) (readings, error) {
	if err := c.connect(ctx); err != nil {
		return nil, err
	}

	vars, err := c.client.systemVariables()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("query ntpd system variables: %w", err)
	}

	system := newReadings(len(systemFields))
	system.update(systemFields, vars)

	return system, nil
}

// connect creates the client on first use. It is kept until Cleanup.
func (c *Collector) connect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.client != nil {
		return nil
	}

	client, err := c.newClient(c.Config)
	if err != nil {
		return fmt.Errorf("connect to ntpd: %w", err)
	}
	c.client = client

	return nil
}

// requireReadings fails a cycle that was canceled or has no usable value.
func (c *Collector) requireReadings(ctx context.Context, system readings) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !system.measured() && !c.peersMeasured() {
		return errors.New("ntpd reports no usable system or peer variables")
	}
	return nil
}
