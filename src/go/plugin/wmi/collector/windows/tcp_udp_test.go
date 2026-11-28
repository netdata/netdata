// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

// TestCollector_SumsBothIPVersions checks the TCP values for both IP versions.
// A sum needs both versions from the same poll. It wraps at 32 bits, like the
// counters it adds, so the Agent unwraps it as it unwraps each counter: its
// incremental algorithm (src/database/rrdset-collection.c) takes a drop for a
// 32-bit wrap only while every value it collected fits in 32 bits, and counts
// the interval as 0 otherwise.
func TestCollector_SumsBothIPVersions(t *testing.T) {
	received := func(segments uint32) queryResult {
		return fixtureRows(map[string]any{"SegmentsReceivedPersec": segments})
	}
	failed := queryResult{
		err: errors.New("invalid class"),
	}
	for name, tc := range map[string]struct {
		tcpv4 queryResult
		tcpv6 queryResult
		want  map[string]metrix.SampleValue
	}{
		"both versions": {
			tcpv4: received(1000),
			tcpv6: received(20),
			want: map[string]metrix.SampleValue{
				"ipv4_tcp_segments_received": 1000,
				"ipv6_tcp_segments_received": 20,
				"tcp_segments_received":      1020,
			},
		},
		"without IPv6": {
			tcpv4: received(1000),
			tcpv6: failed,
			want: map[string]metrix.SampleValue{
				"ipv4_tcp_segments_received": 1000,
			},
		},
		"without IPv4": {
			tcpv4: failed,
			tcpv6: received(20),
			want: map[string]metrix.SampleValue{
				"ipv6_tcp_segments_received": 20,
			},
		},
		"a sum past 32 bits wraps": {
			tcpv4: received(math.MaxUint32 - 9),
			tcpv6: received(30),
			want: map[string]metrix.SampleValue{
				"ipv4_tcp_segments_received": math.MaxUint32 - 9,
				"ipv6_tcp_segments_received": 30,
				"tcp_segments_received":      20,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := configuredCollector()
			c.Collectors.CPU = new(false)
			c.Collectors.Memory = new(false)
			c.Collectors.System = new(false)
			c.Collectors.Disk = new(false)
			c.Collectors.SMB = new(false)
			c.Collectors.Time = new(false)
			session := &fakeSession{
				results: map[string]queryResult{
					querySystemUUID:        systemUUIDResult(),
					queryNetworkInterfaces: fixtureRows(),
					queryTCPv4:             tc.tcpv4,
					queryTCPv6:             tc.tcpv6,
					queryUDPv4:             failed,
					queryUDPv6:             failed,
				},
			}
			c.newSession = func(context.Context) (querySession, error) { return session, nil }
			require.NoError(t, c.Init(t.Context()))

			metrics, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, withAnsweredPing(tc.want), metrics)
		})
	}
}

// TestCollector_ProtocolCountersFeedNativeDimensions checks that each TCP and
// UDP counter reaches the dimension that reads the same counter: the native
// Windows Agent's (src/collectors/windows.plugin/perflib-network.c) for the
// segments and datagrams per IP version, and for the segments of both versions
// summed (tcp46), and the Linux Agent's
// (src/collectors/proc.plugin/proc_net_netstat.c) for the MIB-II counters the
// native agent does not chart: TCP for both versions summed, as Linux counts
// TCP, and UDP per version.
func TestCollector_ProtocolCountersFeedNativeDimensions(t *testing.T) {
	tcp := map[string]nativeDimension{
		"SegmentsReceivedPersec":      {"ip.tcppackets", "received"},
		"SegmentsSentPersec":          {"ip.tcppackets", "sent"},
		"ConnectionsEstablished":      {"ip.tcpsock", "connections"},
		"ConnectionsActive":           {"ip.tcpopens", "active"},
		"ConnectionsPassive":          {"ip.tcpopens", "passive"},
		"ConnectionsReset":            {"ip.tcphandshake", "EstabResets"},
		"ConnectionFailures":          {"ip.tcphandshake", "AttemptFails"},
		"SegmentsRetransmittedPersec": {"ip.tcperrors", "RetransSegs"},
	}
	perVersion := map[string]map[string]nativeDimension{
		queryTCPv4: {
			"SegmentsReceivedPersec": {"ipv4.tcppackets", "received"},
			"SegmentsSentPersec":     {"ipv4.tcppackets", "sent"},
		},
		queryTCPv6: {
			"SegmentsReceivedPersec": {"ipv6.tcppackets", "received"},
			"SegmentsSentPersec":     {"ipv6.tcppackets", "sent"},
		},
		queryUDPv4: {
			"DatagramsReceivedPersec": {"ipv4.udppackets", "received"},
			"DatagramsSentPersec":     {"ipv4.udppackets", "sent"},
			"DatagramsReceivedErrors": {"ipv4.udperrors", "InErrors"},
			"DatagramsNoPortPersec":   {"ipv4.udperrors", "NoPorts"},
		},
		queryUDPv6: {
			"DatagramsReceivedPersec": {"ipv6.udppackets", "received"},
			"DatagramsSentPersec":     {"ipv6.udppackets", "sent"},
			"DatagramsReceivedErrors": {"ipv6.udperrors", "InErrors"},
			"DatagramsNoPortPersec":   {"ipv6.udperrors", "NoPorts"},
		},
	}
	// Each counter of each version has its own value, so a counter or version
	// that reaches the wrong dimension changes the result.
	results := validQueryResults()
	rows := make(map[string]map[string]any)
	next := uint32(1000)
	for query, dimensions := range perVersion {
		row := make(map[string]any)
		properties := slices.Collect(maps.Keys(dimensions))
		if query == queryTCPv4 || query == queryTCPv6 {
			properties = slices.Collect(maps.Keys(tcp))
		}
		slices.Sort(properties)
		for _, property := range properties {
			row[property] = next
			next += 1000
		}
		rows[query] = row
		results[query] = fixtureRows(row)
	}
	want := make(map[nativeDimension]float64)
	for query, dimensions := range perVersion {
		for property, dimension := range dimensions {
			want[dimension] = float64(rows[query][property].(uint32))
		}
	}
	for property, dimension := range tcp {
		want[dimension] = float64(rows[queryTCPv4][property].(uint32) + rows[queryTCPv6][property].(uint32))
	}

	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: results,
			}, nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})
		output := collect(c.UpdateEvery)
		samples := parseSamples(t, output)

		got := make(map[nativeDimension]float64)
		for id, chart := range parseCharts(t, output) {
			if !strings.HasPrefix(chart.context, "ip.") && !strings.HasPrefix(chart.context, "ipv4.") &&
				!strings.HasPrefix(chart.context, "ipv6.") {
				continue
			}
			for dimension, value := range samples[id] {
				got[nativeDimension{chart.context, dimension}] = value
			}
		}
		assert.Equal(t, want, got)
	})
}
