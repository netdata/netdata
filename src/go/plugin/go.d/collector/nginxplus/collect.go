// SPDX-License-Identifier: GPL-3.0-or-later

package nginxplus

import (
	"context"
	"errors"
	"time"
)

func (c *Collector) poll(ctx context.Context) (*nginxMetrics, error) {
	if c.apiVersion == 0 {
		v, err := c.queryAPIVersion(ctx)
		if err != nil {
			return nil, err
		}
		c.apiVersion = v
	}

	now := time.Now()
	if now.Sub(c.queryEndpointsTime) > c.queryEndpointsEvery {
		c.queryEndpointsTime = now
		if err := c.queryAvailableEndpoints(ctx); err != nil {
			return nil, err
		}
	}

	ms := c.queryMetrics(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ms.empty() {
		return nil, errors.New("no metrics collected")
	}

	return ms, nil
}
