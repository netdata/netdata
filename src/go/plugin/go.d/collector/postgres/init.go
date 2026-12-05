// SPDX-License-Identifier: GPL-3.0-or-later

package postgres

import (
	"github.com/netdata/netdata/go/plugins/pkg/matcher"
)

func (c *Collector) initDBSelector() (matcher.Matcher, error) {
	if c.DBSelector == "" {
		return nil, nil
	}

	return matcher.NewSimplePatternsMatcher(c.DBSelector)
}
