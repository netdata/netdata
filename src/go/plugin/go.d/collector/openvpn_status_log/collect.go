// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"context"
	"time"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := c.readStatus(ctx)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	status, err := c.readStatus(ctx)
	if err != nil {
		return err
	}

	c.metrics.writeTotals(status)
	if c.userMatcher != nil {
		c.writeUserMetrics(status.sessions)
	}
	return nil
}

func (c *Collector) readStatus(ctx context.Context) (*vpnStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return readStatusFile(c.LogPath)
}

// writeUserMetrics writes the sessions of the selected users. If a user has several, the last one stays.
func (c *Collector) writeUserMetrics(sessions []clientSession) {
	now := time.Now().Unix()

	for _, session := range sessions {
		if !c.userMatcher.MatchString(session.commonName) {
			continue
		}

		labels := c.metrics.userLabels(session.commonName)
		c.metrics.writeUserTraffic(session, labels)

		if session.connectedSince <= 0 || session.connectedSince > now {
			c.Limit("invalid-connected-since", 1, time.Hour).Warning(
				"skipping the connection time of some users: the status file has no valid start time for them, " +
					"or OpenVPN and Netdata use different time zones",
			)
			continue
		}
		c.metrics.writeUserConnectionTime(now-session.connectedSince, labels)
	}
}
