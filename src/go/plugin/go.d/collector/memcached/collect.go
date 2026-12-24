// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"context"
	"errors"
	"strconv"
	"time"
)

func (c *Collector) collect(ctx context.Context, publish bool) error {
	var limit, used int64
	var haveLimit, haveUsed, found, malformed bool

	err := c.queryStats(ctx, func(field, raw []byte) {
		key := string(field)
		gauge := c.metrics.gauges[key]
		counter := c.metrics.counters[key]
		if gauge == nil && counter == nil && key != "limit_maxbytes" {
			return
		}
		value, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			malformed = true
			return
		}
		found = true
		if !publish {
			return
		}

		switch key {
		case "limit_maxbytes":
			limit, haveLimit = value, true
			return
		case "bytes":
			used, haveUsed = value, true
		}
		if gauge != nil {
			gauge.Observe(float64(value))
		} else {
			counter.ObserveTotal(float64(value))
		}
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("no recognized Memcached stats")
	}
	if publish && malformed {
		c.Limit("memcached:invalid-stat", 1, time.Hour).Warning("skipping non-integer Memcached stats")
	}
	// Missing cache inputs must leave a gap in the free-space signal used by health alerts.
	if haveLimit && haveUsed {
		c.metrics.available.Observe(float64(limit - used))
	}
	return nil
}
