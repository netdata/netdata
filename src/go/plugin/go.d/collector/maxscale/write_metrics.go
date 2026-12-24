// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"math"
	"net"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

func (m *metrics) writeThreads(threads maxscaleThreadsResponse) {
	var total threadStats
	var active, draining, dormant float64
	for _, row := range threads.Data {
		stats := row.Attrs.Stats
		total.Reads += stats.Reads
		total.Writes += stats.Writes
		total.Accepts += stats.Accepts
		total.Errors += stats.Errors
		total.Hangups += stats.Hangups
		total.Sessions += stats.Sessions
		total.Zombies += stats.Zombies
		total.CurrentDescriptors += stats.CurrentDescriptors
		total.QCCache.Hits += stats.QCCache.Hits
		total.QCCache.Misses += stats.QCCache.Misses
		total.QCCache.Inserts += stats.QCCache.Inserts
		total.QCCache.Evictions += stats.QCCache.Evictions

		switch stats.State {
		case "Active":
			active++
		case "Draining":
			draining++
		case "Dormant":
			dormant++
		}
	}

	fields := map[string]metrix.SampleValue{
		"reads":              float64(total.Reads),
		"writes":             float64(total.Writes),
		"accepts":            float64(total.Accepts),
		"errors":             float64(total.Errors),
		"hangups":            float64(total.Hangups),
		"sessions":           float64(total.Sessions),
		"zombies":            float64(total.Zombies),
		"current_fds":        float64(total.CurrentDescriptors),
		"qc_cache_hits":      float64(total.QCCache.Hits),
		"qc_cache_misses":    float64(total.QCCache.Misses),
		"qc_cache_inserts":   float64(total.QCCache.Inserts),
		"qc_cache_evictions": float64(total.QCCache.Evictions),
		"active":             active,
		"draining":           draining,
		"dormant":            dormant,
	}
	if len(threads.Data) == 0 {
		for name := range fields {
			fields[name] = math.NaN()
		}
	}
	m.threads.ObserveFields(fields)
}

func (m *metrics) serverLabels(srv server) metrix.LabelSet {
	params := srv.Attrs.Params
	addr := net.JoinHostPort(params.Address, strconv.Itoa(params.Port))
	return m.meter.LabelSet(
		metrix.Label{Key: "server", Value: srv.ID},
		metrix.Label{Key: "address", Value: addr},
	)
}

func (m *metrics) writeServer(srv selectedServer) {
	// Split on commas only. "Relay Master" and "Binlog Relay" are individual states.
	states := make(map[string]bool)
	for token := range strings.SplitSeq(srv.Attrs.State, ",") {
		if state, ok := serverStates[strings.TrimSpace(token)]; ok {
			states[state] = true
		}
	}
	m.serverState.ObserveStateSet(metrix.StateSetPoint{States: states}, srv.labels)
	m.serverConnections.Observe(float64(srv.Attrs.Statistics.Connections), srv.labels)
}
