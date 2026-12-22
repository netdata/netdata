// SPDX-License-Identifier: GPL-3.0-or-later

package powerdns

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

var (
	errRecursor     = errors.New("the server is PowerDNS Recursor, not PowerDNS Authoritative Server")
	errNoStatistics = errors.New("the response has no PowerDNS Authoritative Server statistics")
)

// recursorStatistics are statistics that PowerDNS Recursor has and the Authoritative Server does not. Recursor serves
// its statistics at the same path.
var recursorStatistics = []string{"over-capacity-drops", "tcp-questions"}

// collectStatistics returns the value of every charted statistic by name. A statistic that PowerDNS did not return, or
// returned without an integer value, stays NaN.
func (c *Collector) collectStatistics(ctx context.Context) (map[string]metrix.SampleValue, error) {
	items, err := c.fetchStatistics(ctx)
	if err != nil {
		return nil, err
	}

	values := newStatisticValues()
	found := false
	for _, item := range items {
		if item.Type != itemTypeSingleValue {
			continue
		}
		if slices.Contains(recursorStatistics, item.Name) {
			return nil, dyncfg.NewPublicError(errRecursor.Error(), errRecursor)
		}
		if _, charted := values[item.Name]; !charted {
			continue
		}

		text, _ := item.Value.(string)
		value, err := strconv.ParseInt(text, 10, 64)
		if err != nil {
			c.Debugf("statistic '%s' has no integer value: %v", item.Name, item.Value)
			continue
		}
		values[item.Name] = metrix.SampleValue(value)
		found = true
	}
	if !found {
		return nil, dyncfg.NewPublicError(errNoStatistics.Error(), errNoStatistics)
	}
	return values, nil
}
