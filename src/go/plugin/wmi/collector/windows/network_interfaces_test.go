// SPDX-License-Identifier: GPL-3.0-or-later

package windows

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/vnodes"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_NetworkAdapterQuery(t *testing.T) {
	ethernet := map[string]any{"Name": "Ethernet", "BytesReceivedPersec": uint64(190), "BytesSentPersec": uint64(30)}
	for name, tc := range map[string]struct {
		interfaces  queryResult
		adapters    queryResult
		wantQueries []string
		wantMetrics map[string]metrix.SampleValue
	}{
		"a failed adapter query keeps the interfaces": {
			interfaces: fixtureRows(ethernet),
			adapters: queryResult{
				err: errors.New("invalid class"),
			},
			wantQueries: []string{queryNetworkInterfaces, queryNetworkAdapters, queryTCPv4, queryTCPv6, queryUDPv4, queryUDPv6},
			wantMetrics: withAnsweredPing(map[string]metrix.SampleValue{
				`network_received_bytes{device="Ethernet",interface_type="real"}`: 190,
				`network_sent_bytes{device="Ethernet",interface_type="real"}`:     30,
				"network_total_received_bytes":                                    190,
				"network_total_sent_bytes":                                        30,
			}),
		},
		// Without the interface list, every adapter would pass for virtual.
		"an empty interface list leaves the adapters out": {
			interfaces:  fixtureRows(),
			adapters:    fixtureRows(ethernet),
			wantQueries: []string{queryNetworkInterfaces, queryTCPv4, queryTCPv6, queryUDPv4, queryUDPv6},
			wantMetrics: withAnsweredPing(map[string]metrix.SampleValue{}),
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := configuredCollector()
			// Only the network group's queries are answered; the other groups
			// fail and add no samples.
			session := &fakeSession{
				results: map[string]queryResult{
					querySystemUUID:        systemUUIDResult(),
					queryNetworkInterfaces: tc.interfaces,
					queryNetworkAdapters:   tc.adapters,
				},
			}
			c.newSession = func(context.Context) (querySession, error) { return session, nil }
			require.NoError(t, c.Init(t.Context()))

			metrics, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, tc.wantMetrics, metrics)
			network := []string{
				queryNetworkInterfaces,
				queryNetworkAdapters,
				queryTCPv4,
				queryTCPv6,
				queryUDPv4,
				queryUDPv6,
			}
			sent := slices.DeleteFunc(metricQueries(session.queries), func(query string) bool {
				return !slices.Contains(network, query)
			})
			assert.Equal(t, tc.wantQueries, sent)
		})
	}
}

// TestCollector_InterfaceCountersFeedNativeDimensions checks that each WMI
// counter reaches the native chart dimension that reads it.
func TestCollector_InterfaceCountersFeedNativeDimensions(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := configuredCollector()
		c.Vnode = "fixture"
		c.newSession = func(context.Context) (querySession, error) {
			return &fakeSession{
				results: timedQueryResults(),
			}, nil
		}
		collect := startJob(t, c, vnodes.VirtualNode{
			Name:     "fixture",
			Hostname: "fixture",
			GUID:     "245dea48-ae2a-4697-a22e-050e7e358afb",
		})
		output := collect(c.UpdateEvery)
		charts := parseCharts(t, output)
		samples := parseSamples(t, output)

		want := make(map[string]map[nativeDimension]float64)
		got := make(map[string]map[nativeDimension]float64)
		for device, base := range map[string]uint64{"Uplink": 1000, "Team Member": 2000} {
			want[device] = make(map[nativeDimension]float64)
			row := nativeInterfaceRow(device, base)
			for property, value := range row {
				if property != "Name" {
					want[device][nativeInterfaceCounters[property]] = float64(value.(uint64))
				}
			}
			// The native agent sets net.net's nic_speed_max to the speed in kilobits/s.
			want[device][nativeDimension{"net.net", "$nic_speed_max"}] = float64(
				row["CurrentBandwidth"].(uint64),
			) / 1000
			got[device] = make(map[nativeDimension]float64)
			for id, chart := range charts {
				if chart.labels["device"] != device {
					continue
				}
				for dimension, value := range samples[id] {
					got[device][nativeDimension{chart.context, dimension}] = value
				}
			}
		}
		assert.Equal(t, want, got)
	})
}
