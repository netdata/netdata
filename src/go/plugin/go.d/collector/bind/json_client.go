// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"errors"
	"net/http"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type counters map[string]uint64

type serverStats struct {
	Version   string               `json:"json-stats-version"`
	OpCodes   counters             `json:"opcodes"`
	RCodes    counters             `json:"rcodes"`
	QTypes    counters             `json:"qtypes"`
	NSStats   counters             `json:"nsstats"`
	ZoneStats counters             `json:"zonestats"`
	Views     map[string]viewStats `json:"views"`
	sparse    bool
}

type viewStats struct {
	Resolver resolverStats `json:"resolver"`
}

type resolverStats struct {
	Stats      counters `json:"stats"`
	QTypes     counters `json:"qtypes"`
	CacheStats counters `json:"cachestats"`
}

func readJSONStats(client *http.Client, req *http.Request) (*serverStats, error) {
	var stats serverStats
	if err := web.DoHTTP(client).RequestJSON(req, &stats); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(stats.Version, "1.") {
		return nil, errors.New("expected BIND JSON v1 statistics")
	}
	// named omits zero-valued server, zone and resolver counters in JSON.
	// Even the whole nsstats or zonestats group can be absent on an idle server.
	stats.sparse = true
	return &stats, nil
}
