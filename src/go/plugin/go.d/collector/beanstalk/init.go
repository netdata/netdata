// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

// initTubeSelector returns the matcher of the tube names to collect. An empty selector matches every tube.
func (c *Collector) initTubeSelector() (matcher.Matcher, error) {
	if c.TubeSelector == "" {
		return matcher.TRUE(), nil
	}
	return matcher.NewSimplePatternsMatcher(c.TubeSelector)
}
