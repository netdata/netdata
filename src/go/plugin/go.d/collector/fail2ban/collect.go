// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package fail2ban

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// discoveryInterval is how often the collector looks for new jails.
const discoveryInterval = 5 * time.Minute

func (c *Collector) check(ctx context.Context) error {
	jails, err := c.queryJails(ctx)
	if err != nil {
		return err
	}
	if len(jails) == 0 {
		return errNoJails
	}
	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	jails, err := c.queryJails(ctx)
	if err != nil {
		return err
	}
	// Having no jails is not an error here: it removes the charts of the last jail.
	c.metrics.write(jails)
	return nil
}

// queryJails returns the status of all known jails. A running fail2ban-client cannot be canceled, so the context is
// checked between the commands.
func (c *Collector) queryJails(ctx context.Context) ([]jailStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if now := c.now(); now.After(c.nextDiscovery) {
		if err := c.discoverJails(); err != nil {
			return nil, fmt.Errorf("list jails: %w", err)
		}
		c.nextDiscovery = now.Add(discoveryInterval)
	}
	if len(c.skippedJails) > 0 {
		c.Limit("fail2ban:skipped-jails", 1, time.Hour).Warningf(
			"skipping jails with unsupported characters in their names: %q", c.skippedJails)
	}

	jails := make([]jailStatus, 0, len(c.jailNames))
	for _, name := range c.jailNames {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		jail, err := c.queryJail(name)
		if errors.Is(err, errJailNotFound) {
			c.Debugf("jail %q does not exist anymore", name)
			c.nextDiscovery = time.Time{}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("query jail %q: %w", name, err)
		}
		jails = append(jails, jail)
	}
	return jails, ctx.Err()
}

func (c *Collector) discoverJails() error {
	output, err := c.client.status()
	if err != nil {
		return err
	}
	names, err := parseJailNames(output)
	if err != nil {
		return err
	}
	c.Debugf("discovered %d jails: %q", len(names), names)

	var supported, skipped []string
	for _, name := range names {
		if reNDSudoValue.MatchString(name) {
			supported = append(supported, name)
		} else {
			skipped = append(skipped, name)
		}
	}
	if len(supported) == 0 {
		return fmt.Errorf("all active jails have unsupported characters in their names: %q", skipped)
	}
	c.jailNames, c.skippedJails = supported, skipped
	return nil
}

func (c *Collector) queryJail(name string) (jailStatus, error) {
	output, err := c.client.jailStatus(name)
	if err != nil {
		return jailStatus{}, err
	}
	return parseJailStatus(name, output)
}
