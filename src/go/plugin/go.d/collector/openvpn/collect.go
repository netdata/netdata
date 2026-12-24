// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"context"
	"fmt"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.client.Connect(); err != nil {
		return fmt.Errorf("connect to OpenVPN: %w", err)
	}
	defer func() { _ = c.client.Disconnect() }()

	stats, err := c.client.LoadStats()
	if err != nil {
		return fmt.Errorf("load-stats: %w", err)
	}
	c.metrics.clients.Observe(float64(stats.NumOfClients))
	c.metrics.bytesIn.ObserveTotal(float64(stats.BytesIn))
	c.metrics.bytesOut.ObserveTotal(float64(stats.BytesOut))

	if err := ctx.Err(); err != nil {
		return err
	}
	if c.perUserMatcher == nil {
		return nil
	}

	users, err := c.client.Users()
	if err != nil {
		return fmt.Errorf("status 3: %w", err)
	}
	now := time.Now().Unix()
	for _, user := range users {
		name := user.Username
		if name == "UNDEF" {
			name = user.CommonName
		}
		if c.perUserMatcher.MatchString(name) {
			c.metrics.observeUser(name, user, now)
		}
	}
	return ctx.Err()
}
