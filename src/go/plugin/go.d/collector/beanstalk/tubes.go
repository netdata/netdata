// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// trackedTube is a tube that has charts.
type trackedTube struct {
	name   string
	labels metrix.LabelSet
	read   bool // read in the current collection
}

// trackTube returns the tracked tube of a name, and starts tracking a tube seen for the first time. Chart IDs replace
// the dots of a tube name with underscores, so tubes such as app.one and app_one would add up their readings in the
// same charts. The tube tracked first keeps the charts, and trackTube returns nil for the other one.
func (c *Collector) trackTube(name string) *trackedTube {
	key := strings.ReplaceAll(name, ".", "_")

	tube, ok := c.trackedTubes[key]
	if !ok {
		tube = &trackedTube{
			name:   name,
			labels: c.tubeMetrics.labels(name),
		}
		c.trackedTubes[key] = tube
		return tube
	}

	if tube.name != name {
		c.Limit("beanstalk:duplicate-tube", 1, time.Hour).
			Warningf("skipping tube %q: its chart ID is taken by %q", name, tube.name)
		return nil
	}

	return tube
}
