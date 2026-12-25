// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"slices"
	"strconv"
)

// serverStats has the values of the statistics that Netdata uses, by their Memcached names.
type serverStats map[string]int64

const (
	statUsedBytes  = "bytes"
	statLimitBytes = "limit_maxbytes"
	// statFlashLimitBytes is only in the reply of a Memcached that also stores items on flash (extstore).
	statFlashLimitBytes = "extstore_limit_maxbytes"
)

// chartedGauges and chartedCounters are the statistics that the charts show.
var (
	chartedGauges = []string{
		statUsedBytes,
		"curr_connections",
		"curr_items",
	}
	chartedCounters = []string{
		"bytes_read",
		"bytes_written",
		"cas_badval",
		"cas_hits",
		"cas_misses",
		"cmd_get",
		"cmd_set",
		"cmd_touch",
		"decr_hits",
		"decr_misses",
		"delete_hits",
		"delete_misses",
		"evictions",
		"get_hits",
		"get_misses",
		"incr_hits",
		"incr_misses",
		"reclaimed",
		"rejected_connections",
		"total_connections",
		"total_items",
		"touch_hits",
		"touch_misses",
	}
)

var usedStats = slices.Concat(chartedGauges, chartedCounters, []string{statLimitBytes, statFlashLimitBytes})

// set ignores the statistics that Netdata does not use, and values that are not integers.
func (s serverStats) set(name, value []byte) {
	i := slices.Index(usedStats, string(name))
	if i == -1 {
		return
	}
	if v, err := strconv.ParseInt(string(value), 10, 64); err == nil {
		s[usedStats[i]] = v
	}
}

// availableBytes returns the free memory of the cache. It is unknown with flash storage, because Memcached then counts
// the items on flash as used bytes too.
func (s serverStats) availableBytes() (int64, bool) {
	limit, hasLimit := s[statLimitBytes]
	used, hasUsed := s[statUsedBytes]
	_, hasFlash := s[statFlashLimitBytes]

	return limit - used, hasLimit && hasUsed && !hasFlash
}
