// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import "github.com/netdata/netdata/go/plugins/pkg/matcher"

func newDestinationGroup(kind, pattern string, limit int) (destinationGroup, error) {
	filter := matcher.TRUE()
	if pattern != "" {
		var err error
		filter, err = matcher.NewSimplePatternsMatcher(pattern)
		if err != nil {
			return destinationGroup{}, err
		}
	}
	return destinationGroup{
		kind:   kind,
		filter: filter,
		limit:  limit,
	}, nil
}
