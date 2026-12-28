// SPDX-License-Identifier: GPL-3.0-or-later

package vcsa

import (
	"math"
	"slices"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (c *Collector) writeMetrics(results []healthResult) {
	for i, check := range c.checks {
		check.status.ObservePoint(metrix.MeasureSetPoint{
			Values: stateValues(check.states, results[i]),
		})
	}
}

// stateValues returns 1 for the reported state and 0 for the others. A failed request leaves a gap in all of them. A
// StateSet cannot express that.
func stateValues(states []string, result healthResult) []metrix.SampleValue {
	if result.err != nil {
		return slices.Repeat([]metrix.SampleValue{math.NaN()}, len(states))
	}

	active := slices.Index(states, result.state)
	if active == -1 {
		active = slices.Index(states, stateUnknown)
	}
	values := make([]metrix.SampleValue, len(states))
	values[active] = 1
	return values
}
