// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"context"
	"fmt"
	"math"
)

func (c *Collector) collect(ctx context.Context) error {
	remaining, err := c.remainingTime(ctx)
	if err != nil {
		return err
	}

	c.metrics.expiry.Observe(math.Trunc(remaining))
	c.metrics.daysUntilWarn.Observe(float64(c.DaysUntilWarn))
	c.metrics.daysUntilCrit.Observe(float64(c.DaysUntilCrit))
	return nil
}

func (c *Collector) remainingTime(ctx context.Context) (float64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	// The WHOIS client supports a timeout but does not accept a context.
	remaining, err := c.prov.remainingTime()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	if err != nil {
		return 0, fmt.Errorf("%w (source: %s)", err, c.Source)
	}
	return remaining, nil
}
