// SPDX-License-Identifier: GPL-3.0-or-later

package riakkv

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

var errNoStats = errors.New("the response has no Riak KV statistics")

// collectStats returns the value of every charted statistic by name. It leaves out the ones that Riak did not return,
// or returned without a number: a statistic turned off with "riak admin stat disable" has the value "disabled".
func (c *Collector) collectStats(ctx context.Context) (map[string]metrix.SampleValue, error) {
	response, err := c.fetchStats(ctx)
	if err != nil {
		return nil, err
	}

	stats := make(map[string]metrix.SampleValue, len(c.metrics))
	for name := range c.metrics {
		switch value := response[name].(type) {
		case nil:
		case float64:
			stats[name] = value
		default:
			c.Debugf("skipping statistic %s: %v is not a number", name, value)
		}
	}
	if len(stats) == 0 {
		return nil, dyncfg.NewPublicError(errNoStats.Error(), errNoStats)
	}
	return stats, nil
}
