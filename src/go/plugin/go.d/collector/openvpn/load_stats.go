// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"fmt"
	"regexp"
	"strconv"
)

// loadStats has the totals of the server.
type loadStats struct {
	clients  int64
	bytesIn  int64
	bytesOut int64
}

var reLoadStats = regexp.MustCompile(`^SUCCESS: nclients=(\d+),bytesin=(\d+),bytesout=(\d+)$`)

func parseLoadStats(line string) (*loadStats, error) {
	match := reLoadStats.FindStringSubmatch(line)
	if match == nil {
		return nil, unexpectedReply(line)
	}

	var stats loadStats
	for i, field := range []*int64{&stats.clients, &stats.bytesIn, &stats.bytesOut} {
		value, err := strconv.ParseInt(match[i+1], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%w: %s", err, line)
		}
		*field = value
	}
	return &stats, nil
}
