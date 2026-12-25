// SPDX-License-Identifier: GPL-3.0-or-later

package chrony

import (
	"context"
	"fmt"
	"time"

	"github.com/facebook/time/ntp/chrony"
)

// readings are the replies of one collection.
type readings struct {
	collectedAt time.Time
	tracking    *chrony.ReplyTracking
	activity    *chrony.ReplyActivity // nil when activityErr is set
	activityErr error
	packets     packetTotals
}

// check starts the job only when chronyd answers both requests.
func (c *Collector) check(ctx context.Context) error {
	r, err := c.query(ctx)
	if err != nil {
		return err
	}
	return r.activityErr
}

func (c *Collector) collect(ctx context.Context) error {
	r, err := c.query(ctx)
	if err != nil {
		return err
	}
	if r.activityErr != nil {
		// The tracking reply is still valid; the activity and packet charts get gaps.
		c.Limit("chrony:activity", 1, time.Hour).Warning(r.activityErr)
	}

	c.mx.writeTracking(r.tracking, r.collectedAt)
	c.mx.writeActivity(r.activity)
	if c.serverStatsDetected {
		c.mx.writePackets(r.packets)
	}
	return nil
}

// query fails when it cannot connect, chronyd does not answer the tracking request, or ctx is done. A failed
// activity request is returned in the readings, and serverstats runs only after a successful one.
func (c *Collector) query(ctx context.Context) (readings, error) {
	if err := ctx.Err(); err != nil {
		return readings{}, err
	}
	if c.client == nil {
		client, err := c.newClient(c.Config)
		if err != nil {
			return readings{}, fmt.Errorf("connect to chronyd: %w", err)
		}
		c.client = client
	}

	tracking, err := c.client.tracking()
	if ctx.Err() != nil {
		return readings{}, ctx.Err()
	}
	if err != nil {
		return readings{}, fmt.Errorf("collect tracking: %w", err)
	}
	r := readings{
		collectedAt: time.Now(),
		tracking:    tracking,
		packets:     missingPacketTotals(),
	}

	activity, err := c.client.activity()
	if ctx.Err() != nil {
		return readings{}, ctx.Err()
	}
	if err != nil {
		r.activityErr = fmt.Errorf("collect activity: %w", err)
		return r, nil
	}
	r.activity = activity

	if c.chronyc != nil {
		r.packets, err = c.queryServerStats()
		if ctx.Err() != nil {
			return readings{}, ctx.Err()
		}
		if err != nil {
			c.Warningf("collect server stats: %v (disabling serverstats)", err)
			c.chronyc = nil
		} else {
			c.serverStatsDetected = true
		}
	}

	return r, nil
}

func (c *Collector) queryServerStats() (packetTotals, error) {
	output, err := c.chronyc.serverStats()
	if err != nil {
		return missingPacketTotals(), err
	}
	return parseServerStats(output)
}
