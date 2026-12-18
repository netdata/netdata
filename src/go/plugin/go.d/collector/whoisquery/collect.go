// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"context"
	"fmt"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	expiration, err := c.lookUpExpirationDate(ctx)
	if err != nil {
		return err
	}

	// Whole seconds, truncated toward zero. Negative once the domain has expired.
	c.metrics.expiry.Observe(time.Until(expiration).Truncate(time.Second).Seconds())
	c.metrics.daysUntilWarn.Observe(float64(c.DaysUntilWarn))
	c.metrics.daysUntilCrit.Observe(float64(c.DaysUntilCrit))

	return nil
}

func (c *Collector) lookUpExpirationDate(ctx context.Context) (time.Time, error) {
	expiration, err := c.whois.expirationDate(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w (source: %s)", err, c.Source)
	}
	return expiration, nil
}
