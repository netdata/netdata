// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func readJSONStats(client *http.Client, req *http.Request) (*serverStats, error) {
	var stats serverStats
	if err := web.DoHTTP(client).RequestJSON(req, &stats); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(stats.StatsVersion, "1.") {
		return nil, errors.New("expected BIND JSON v1 statistics")
	}
	stats.zeros = jsonImplicitZeros(stats.Version)
	return &stats, nil
}

// jsonImplicitZeros returns the counters that an absent JSON value reports as zero.
// named omits zero-valued server, zone and resolver counters in JSON. Even the
// whole nsstats or zonestats group can be absent on an idle server. Counters
// added in later releases are zero only on releases that have them.
func jsonImplicitZeros(version string) implicitZeros {
	zeros := implicitZeros{
		base: true,
	}
	// Read only the numeric release prefix. Distribution builds append suffixes.
	var minor, patch int
	if n, _ := fmt.Sscanf(version, "9.%d.%d", &minor, &patch); n == 2 {
		zeros.staleAndPrefetch = minor >= 12
		zeros.recursiveLimit = minor >= 16
		zeros.clientQuota = minor >= 20 || (minor == 18 && patch >= 16)
	}
	return zeros
}
