// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"context"
	"slices"
	"time"
)

func (c *Collector) check(ctx context.Context) error {
	_, err := readStatusFile(ctx, c.LogPath)
	return err
}

func (c *Collector) collect(ctx context.Context) error {
	status, err := readStatusFile(ctx, c.LogPath)
	if err != nil {
		return err
	}

	c.metrics.writeTotals(status)
	if c.userMatcher != nil {
		c.writeUserMetrics(status.sessions)
	}
	return nil
}

// writeUserMetrics writes the last session of each selected user.
func (c *Collector) writeUserMetrics(sessions []clientSession) {
	now := time.Now().Unix()
	written := make(map[string]bool)

	for _, session := range slices.Backward(sessions) {
		if written[session.commonName] || !c.userMatcher.MatchString(session.commonName) {
			continue
		}
		written[session.commonName] = true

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
