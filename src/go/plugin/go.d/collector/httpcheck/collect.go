// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import "context"

// collect sends one request. Its outcome is always a sample; an error means the check did not
// run, so the cycle publishes nothing.
func (c *Collector) collect(ctx context.Context) error {
	result, err := c.probe(ctx)
	if err != nil {
		return err
	}

	c.updateStateDuration(result.status)
	c.writeMetrics(result)

	return nil
}

// updateStateDuration counts whole intervals, so a new status starts at one update_every.
func (c *Collector) updateStateDuration(status string) {
	if status != c.lastStatus {
		c.lastStatus = status
		c.stateDuration = 0
	}
	c.stateDuration += c.UpdateEvery
}

func (c *Collector) writeMetrics(result probeResult) {
	c.metrics.status.Enable(result.status)
	c.metrics.stateDuration.Observe(float64(c.stateDuration))
	c.metrics.responseTime.Observe(float64(result.responseTime.Milliseconds()))
	c.metrics.responseLength.Observe(float64(result.responseLength))
}
