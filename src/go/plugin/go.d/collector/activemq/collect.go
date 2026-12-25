// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import "context"

var errNothingToMonitor = publicError(
	"no queues or topics to monitor; check that ActiveMQ has them and that the filters accept them")

// check succeeds when ActiveMQ reports a queue or topic that can have charts.
func (c *Collector) check(ctx context.Context) error {
	inv, err := c.fetchInventory(ctx)
	if err != nil {
		return err
	}
	if len(c.queues.selectMatching(inv.queues)) == 0 && len(c.topics.selectMatching(inv.topics)) == 0 {
		return errNothingToMonitor
	}
	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	inv, err := c.fetchInventory(ctx)
	if err != nil {
		return err
	}

	c.trackDestinations(&c.queues, inv.queues)
	c.trackDestinations(&c.topics, inv.topics)

	c.metrics.write(&c.queues)
	c.metrics.write(&c.topics)

	return nil
}
