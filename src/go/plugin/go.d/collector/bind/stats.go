// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"net/http"
	"time"
)

// statsReader requests one /server snapshot in one wire format.
type statsReader func(client *http.Client, req *http.Request) (*serverStats, error)

// counters maps BIND's statistics-channel counter names to their values.
type counters map[string]uint64

// serverStats is one snapshot of the server and its views. The JSON channel
// decodes into it directly; the XML reader fills the fields that XML reports.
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

type viewStats struct {
	Resolver resolverStats `json:"resolver"`
}

type resolverStats struct {
	Stats      counters `json:"stats"`
	QTypes     counters `json:"qtypes"`
	CacheStats counters `json:"cachestats"`
}

// implicitZeros tells which absent counters mean zero. JSON omits zeros, and
// the set of supported counters can change even within one statistics format
// version (for example ClientQuota in BIND 9.18.16). XML reports these
// counters explicitly, so all flags stay false.
type implicitZeros struct {
	base             bool
	staleAndPrefetch bool
	recursiveLimit   bool
	clientQuota      bool
}

// uptimeSeconds uses two timestamps from named, so a remote clock offset cancels out.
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
