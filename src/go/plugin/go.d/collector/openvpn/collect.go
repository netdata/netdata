// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"context"
)

func (c *Collector) check(ctx context.Context) error {
	client, err := c.connect(ctx)
	if err != nil {
		return err
	}
	defer client.disconnect()

	version, err := client.queryVersion()
	if err != nil {
		return err
	}

	c.Infof("connected to %s", version)
	return ctx.Err()
}

func (c *Collector) collect(ctx context.Context) error {
	client, err := c.connect(ctx)
	if err != nil {
		return err
	}
	defer client.disconnect()

	stats, err := client.queryLoadStats()
	if err != nil {
		return err
	}
	c.metrics.writeLoadStats(stats)

	if c.userMatcher != nil {
		status, err := client.queryStatus()
		if err != nil {
			return err
		}
		c.writeUserMetrics(status)
	}
	return ctx.Err()
}

// connect opens a connection for one poll. OpenVPN serves one management client at a time, so a connection that stays
// open would lock out the other tools.
func (c *Collector) connect(ctx context.Context) (*managementClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	client := newManagementClient(c.Config)
	if err := client.connect(); err != nil {
		return nil, err
	}
	return client, nil
}

// writeUserMetrics writes the sessions of the selected users. If a user has several, the last one stays.
func (c *Collector) writeUserMetrics(status *serverStatus) {
	for _, session := range status.sessions {
		if c.userMatcher.MatchString(session.user) {
			c.metrics.writeUserSession(session, status.time)
		}
	}
}
