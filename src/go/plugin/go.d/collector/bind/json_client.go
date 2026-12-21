// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type counters map[string]uint64

type serverStats struct {
	StatsVersion string               `json:"json-stats-version"`
	Version      string               `json:"version"`
	BootTime     string               `json:"boot-time"`
	CurrentTime  string               `json:"current-time"`
	Dispatch     counters             `json:"resstats"`
	OpCodes      counters             `json:"opcodes"`
	RCodes       counters             `json:"rcodes"`
	QTypes       counters             `json:"qtypes"`
	NSStats      counters             `json:"nsstats"`
	ZoneStats    counters             `json:"zonestats"`
	Views        map[string]viewStats `json:"views"`
	zeros        implicitZeros
}

// JSON omits zeros. The set of supported counters can change even within
// one statistics format version (e.g. ClientQuota in BIND 9.18.16).
// XML reports these counters explicitly, so all flags stay false.
type implicitZeros struct {
	base             bool
	staleAndPrefetch bool
	recursiveLimit   bool
	clientQuota      bool
}

// Both timestamps come from named, so a remote clock offset cancels out.
func (s *serverStats) uptimeSeconds() (float64, bool) {
	boot, err := time.Parse(time.RFC3339Nano, s.BootTime)
	if err != nil {
		return 0, false
	}
	now, err := time.Parse(time.RFC3339Nano, s.CurrentTime)
	if err != nil || now.Before(boot) {
		return 0, false
	}
	return float64(now.Sub(boot) / time.Second), true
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
	if !strings.HasPrefix(stats.StatsVersion, "1.") {
		return nil, errors.New("expected BIND JSON v1 statistics")
	}
	// named omits zero-valued server, zone and resolver counters in JSON.
	// Even the whole nsstats or zonestats group can be absent on an idle server.
	stats.zeros.base = true
	// Read only the numeric release prefix. Distribution builds append suffixes.
	var minor, patch int
	if n, _ := fmt.Sscanf(stats.Version, "9.%d.%d", &minor, &patch); n == 2 {
		stats.zeros.staleAndPrefetch = minor >= 12
		stats.zeros.recursiveLimit = minor >= 16
		stats.zeros.clientQuota = minor >= 20 || (minor == 18 && patch >= 16)
	}
	return &stats, nil
}
