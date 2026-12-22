// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns_recursor

import (
	"context"
	"errors"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

var errNoStatistics = errors.New("the response has no PowerDNS Recursor statistics")

// requiredStatistics identify PowerDNS Recursor. The Authoritative Server and DNSdist serve their own statistics at the
// same path, and neither has both of these.
var requiredStatistics = []string{"over-capacity-drops", "tcp-questions"}

// collectStatistics returns the value of every charted statistic by name. A statistic that PowerDNS Recursor did not
// return, or returned without an integer value, stays NaN.
func (c *Collector) collectStatistics(ctx context.Context) (map[string]metrix.SampleValue, error) {
	items, err := c.fetchStatistics(ctx)
	if err != nil {
		return nil, err
	}

	values := newStatisticValues()
	for _, item := range items {
		if _, charted := values[item.Name]; !charted || item.Type != itemTypeSingleValue {
			continue
		}

		text, _ := item.Value.(string)
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			c.Debugf("statistic '%s' has no integer value: %v", item.Name, item.Value)
			continue
		}
		values[item.Name] = metrix.SampleValue(value)
	}

	for _, name := range requiredStatistics {
		if math.IsNaN(values[name]) {
			return nil, dyncfg.NewPublicError(errNoStatistics.Error(), errNoStatistics)
		}
	}
	return values, nil
}
