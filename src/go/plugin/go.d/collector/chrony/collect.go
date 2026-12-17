// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"context"
	"fmt"
	"time"

	"github.com/facebook/time/ntp/chrony"
)

type readings struct {
	tracking    *chrony.ReplyTracking
	collectedAt time.Time
	activity    *chrony.ReplyActivity
	packets     packetTotals
}

func (c *Collector) collect(ctx context.Context) (readings, error) {
	if err := ctx.Err(); err != nil {
		return readings{}, err
	}
	if c.conn == nil {
		conn, err := c.newConn(c.Config)
		if err != nil {
			return readings{}, fmt.Errorf("connect to chronyd: %w", err)
		}
		c.conn = conn
	}

	tracking, err := c.conn.tracking()
	if ctx.Err() != nil {
		return readings{}, ctx.Err()
	}
	if err != nil {
		return readings{}, fmt.Errorf("collect tracking: %w", err)
	}
	data := readings{
		tracking:    tracking,
		collectedAt: time.Now(),
		packets:     missingPacketTotals(),
	}

	activity, err := c.conn.activity()
	if ctx.Err() != nil {
		return readings{}, ctx.Err()
	}
	if err != nil {
		return data, fmt.Errorf("collect activity: %w", err)
	}
	data.activity = activity

	if c.exec != nil {
		err := c.collectServerStats(&data.packets)
		if ctx.Err() != nil {
			return readings{}, ctx.Err()
		}
		if err != nil {
			c.Warningf("collect server stats: %v (disabling serverstats)", err)
			c.exec = nil
		} else {
			// A successful probe enables both packet charts even if the first poll fails.
			c.hasServerStats = true
		}
	}

	return data, nil
}
