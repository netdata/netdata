// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"context"
	"errors"
	"math"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	jsonConfig, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yamlConfig, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, jsonConfig, yamlConfig)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.Address = ""
	require.Error(t, c.Init(t.Context()))
}

func TestCollector_Cleanup(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *Collector) error{
		"after check":   func(t *testing.T, c *Collector) error { return c.Check(t.Context()) },
		"after collect": func(t *testing.T, c *Collector) error { return collectCycle(t, c, t.Context()) },
	} {
		t.Run(name, func(t *testing.T) {
			client := fixtureClient()
			c := New()
			c.Cleanup(t.Context())
			c.newClient = func(Config) (ntpConn, error) { return client, nil }
			require.NoError(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
			assert.Zero(t, client.closed)

			require.NoError(t, prepare(t, c))
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.Equal(t, 1, client.closed)
		})
	}
}

func TestCollector_CheckAndCollect(t *testing.T) {
	tests := map[string]struct {
		client     *mockClient
		wantErr    string
		wantSystem bool
		wantPeer   bool
	}{
		"system and peers": {
			client:     fixtureClient(),
			wantSystem: true,
			wantPeer:   true,
		},
		"list failed": {
			client: &mockClient{
				system:  map[string]string{"offset": "0"},
				listErr: true,
			},
			wantSystem: true,
		},
		"peer failed during discovery": {
			client: &mockClient{
				system: map[string]string{"offset": "0"},
				ids:    []uint16{1},
			},
			wantSystem: true,
		},
		"only peer data": {
			client: &mockClient{
				system: map[string]string{"version": "ntpd"},
				ids:    []uint16{1},
				peers:  map[uint16]map[string]string{1: {"srcadr": "203.0.113.1", "offset": "0"}},
			},
			wantPeer: true,
		},
		"client failed": {wantErr: "creating NTP client"},
		"system failed": {client: &mockClient{}, wantErr: "querying NTP system info"},
		"no usable readings": {
			client: &mockClient{
				system: map[string]string{"frequency": "- 7.734", "offset": "NaN", "stratum": "+Inf", "leap": "0"},
			},
			wantErr: "no metrics collected",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.client, true)
			err := c.Check(t.Context())
			assert.Empty(t, samples(c))
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				require.ErrorContains(t, collectCycle(t, c, t.Context()), test.wantErr)
				assert.Empty(t, samples(c))
				return
			}
			require.NoError(t, err)
			require.NoError(t, collectCycle(t, c, t.Context()))
			got := samples(c)
			assert.Equal(t, test.wantSystem, len(got[""]) > 0)
			assert.Equal(t, test.wantPeer, len(got["203.0.113.1"]) > 0)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, enabled := range map[string]bool{"system only": false, "with peers": true} {
		t.Run(name, func(t *testing.T) {
			client := fixtureClient()
			c := newTestCollector(t, client, enabled)
			require.NoError(t, c.Check(t.Context()))
			require.NoError(t, collectCycle(t, c, t.Context()))

			want := map[string]map[string]float64{
				"": {
					"system_offset":     -149638,
					"system_sys_jitter": 1648010,
					"system_clk_jitter": 626000,
					"system_frequency":  -7734000,
					"system_clk_wander": 81000,
					"system_rootdelay":  10385000,
					"system_rootdisp":   23404000,
					"system_stratum":    2000000,
					"system_tc":         7000000,
					"system_mintc":      3000000,
					"system_precision":  -24000000,
				},
			}
			if enabled {
				want["203.0.113.1"] = map[string]float64{
					"peer_delay":      10464000,
					"peer_dispersion": 5376000,
					"peer_hmode":      3000000,
					"peer_hpoll":      7000000,
					"peer_jitter":     5204000,
					"peer_offset":     312000,
					"peer_pmode":      4000000,
					"peer_ppoll":      6000000,
					"peer_precision":  -21000000,
					"peer_rootdelay":  198000,
					"peer_rootdisp":   14465000,
					"peer_stratum":    2000000,
					"peer_xleave":     95000,
				}
				assert.Equal(t, 1, client.lists)
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			} else {
				assert.Zero(t, client.lists)
				assert.Empty(t, client.queries)
			}
			assert.Equal(t, want, samples(c))
		})
	}
}

func TestCollector_PeerSelection(t *testing.T) {
	client := &mockClient{
		system: map[string]string{"offset": "0"},
		ids:    []uint16{1, 2, 3, 4, 5, 6, 7, 8},
		peers: map[uint16]map[string]string{
			1: {"srcadr": "0.0.0.0", "offset": "1"},
			2: {"srcadr": "127.127.1.0", "offset": "2"},
			3: {"srcadr": "invalid", "offset": "3"},
			4: {"offset": "4"},
			5: {"srcadr": "203.0.113.1", "offset": "5", "delay": "5"},
			6: {"srcadr": "203.0.113.1", "offset": "6", "delay": "invalid"},
			7: {"srcadr": "2001:db8::1", "offset": "7"},
		},
	}
	c := newTestCollector(t, client, true)
	require.NoError(t, c.Check(t.Context()))
	client.queries = nil
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.Equal(t, []uint16{5, 6, 7}, client.queries)
	assert.Equal(t, map[string]map[string]float64{
		"":            {"system_offset": 0},
		"203.0.113.1": {"peer_offset": 6000000, "peer_delay": 5000000},
		"2001:db8::1": {"peer_offset": 7000000},
	}, samples(c))

	// A reused association must not bypass discovery or update the old address.
	client.peers[7]["srcadr"] = "127.0.0.1"
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.NotContains(t, samples(c), "2001:db8::1")
	assert.NotContains(t, samples(c), "127.0.0.1")
}

func TestCollector_AbortAndRecover(t *testing.T) {
	client := fixtureClient()
	c := newTestCollector(t, client, true)
	require.NoError(t, collectCycle(t, c, t.Context()))
	first := samples(c)
	success := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	system := client.system
	client.system = nil
	require.Error(t, collectCycle(t, c, t.Context()))
	assert.Empty(t, samples(c))
	client.system = system

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.onPeer = cancel
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)
	assert.Empty(t, samples(c))
	assert.Equal(t, success, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	client.onPeer = nil
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.Equal(t, first, samples(c))
}

func TestCollector_InterruptedDiscovery(t *testing.T) {
	client := fixtureClient()
	c := newTestCollector(t, client, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Cancellation during the last association lookup must not cache an empty inventory.
	peers := client.peers
	client.peers = nil
	client.onPeer = cancel
	require.ErrorIs(t, collectCycle(t, c, ctx), context.Canceled)

	client.peers = peers
	client.onPeer = nil
	require.NoError(t, collectCycle(t, c, t.Context()))
	assert.Contains(t, samples(c), "203.0.113.1")
}

func newTestCollector(t *testing.T, client *mockClient, peers bool) *Collector {
	t.Helper()
	c := New()
	c.CollectPeers = peers
	c.newClient = func(Config) (ntpConn, error) {
		if client == nil {
			return nil, errors.New("dial failed")
		}
		return client, nil
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collectCycle(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// samples returns only measured fields, grouped by source address. The system has no address.
func samples(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, v float64) {
		if math.IsNaN(v) {
			return
		}
		addr, _ := labels.Get("peer_address")
		if out[addr] == nil {
			out[addr] = make(map[string]float64)
		}
		out[addr][name] = v
	})
	return out
}

type mockClient struct {
	system  map[string]string
	ids     []uint16
	peers   map[uint16]map[string]string
	listErr bool
	onPeer  func()
	lists   int
	queries []uint16
	closed  int
}

// Adapted from the ntpd 4.2.8p15 responses. Use distinct host and peer poll exponents.
func fixtureClient() *mockClient {
	return &mockClient{
		system: map[string]string{
			"rootdelay": "10.385", "tc": "7", "mintc": "3", "sys_jitter": "1.648010",
			"stratum": "2", "precision": "-24", "offset": "-0.149638", "frequency": "-7.734",
			"clk_wander": "0.081", "rootdisp": "23.404", "clk_jitter": "0.626", "leap": "0",
		},
		ids: []uint16{1},
		peers: map[uint16]map[string]string{
			1: {
				"srcadr": "203.0.113.1", "delay": "10.464", "dispersion": "5.376", "hmode": "3",
				"hpoll": "7", "jitter": "5.204", "offset": "0.312", "pmode": "4", "ppoll": "6",
				"precision": "-21", "rootdelay": "0.198", "rootdisp": "14.465", "stratum": "2",
				"unreach": "0", "xleave": "0.095",
			},
		},
	}
}

func (m *mockClient) systemInfo() (map[string]string, error) {
	if m.system == nil {
		return nil, errors.New("system unavailable")
	}
	return m.system, nil
}

func (m *mockClient) peerIDs() ([]uint16, error) {
	m.lists++
	if m.listErr {
		return nil, errors.New("list unavailable")
	}
	return m.ids, nil
}

func (m *mockClient) peerInfo(id uint16) (map[string]string, error) {
	m.queries = append(m.queries, id)
	if m.onPeer != nil {
		m.onPeer()
	}
	if m.peers[id] == nil {
		return nil, errors.New("peer unavailable")
	}
	return m.peers[id], nil
}

func (m *mockClient) close() { m.closed++ }
