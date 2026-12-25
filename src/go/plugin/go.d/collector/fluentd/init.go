// SPDX-License-Identifier: GPL-3.0-or-later

package fluentd

import "github.com/netdata/netdata/go/plugins/pkg/matcher"

func (c *Collector) initPermitPluginMatcher() (matcher.Matcher, error) {
	if c.PermitPlugin == "" {
		return matcher.TRUE(), nil
	}

	return matcher.NewSimplePatternsMatcher(c.PermitPlugin)
}
