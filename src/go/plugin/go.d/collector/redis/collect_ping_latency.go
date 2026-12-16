// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"time"
)

func (c *Collector) collectPingLatency(ctx context.Context) error {
	var low, high, sum, count int64
	for range c.PingSamples {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		err := c.rdb.Ping(ctx).Err()
		elapsed := time.Since(start).Microseconds()
		if err != nil {
			c.Debug(err)
			continue
		}
		if count == 0 || elapsed < low {
			low = elapsed
		}
		high = max(high, elapsed)
		sum += elapsed
		count++
	}
	if count > 0 {
		c.metrics.pingMin.Observe(float64(low))
		c.metrics.pingMax.Observe(float64(high))
		c.metrics.pingAvg.Observe(float64(sum / count))
	}
	return ctx.Err()
}
