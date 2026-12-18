// SPDX-License-Identifier: GPL-3.0-or-later

package ntpd

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/facebook/time/ntp/control"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  func(*Config)
		wantErr bool
	}{
		"default config": {
			config: func(*Config) {},
		},
		"empty address": {
			config:  func(cfg *Config) { cfg.Address = "" },
			wantErr: true,
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			tc.config(&c.Config)
			if tc.wantErr {
				assert.Error(t, c.Init(t.Context()))
			} else {
				assert.NoError(t, c.Init(t.Context()))
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *Collector) error{
		"after check":   func(t *testing.T, c *Collector) error { return c.Check(t.Context()) },
		"after collect": func(t *testing.T, c *Collector) error { return collectCycle(t.Context(), c) },
	} {
		t.Run(name, func(t *testing.T) {
			daemon := fixtureNTPD()
			c := New()
			c.Cleanup(t.Context())
			c.newClient = func(Config) (ntpdClient, error) { return daemon, nil }
			require.NoError(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
			assert.Zero(t, daemon.closed)

			require.NoError(t, prepare(t, c))
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.Equal(t, 1, daemon.closed)
		})
	}
}

func TestCollector_CollectFromDaemon(t *testing.T) {
	daemon := fixtureNTPD()
	daemon.assocs = append(daemon.assocs, 2)
	daemon.peers[2] = map[string]string{"srcadr": "127.127.1.0", "offset": "0"} // a reference clock
	c := New()
	c.Address = serveNTPD(t, daemon)
	c.CollectPeers = true
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	require.NoError(t, c.Check(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, fixtureSamples(true), samples(c))
}

func TestCollector_DaemonDoesNotAnswer(t *testing.T) {
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	c := New()
	c.Address = conn.LocalAddr().String()
	c.Timeout = confopt.Duration(50 * time.Millisecond)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	require.ErrorIs(t, c.Check(t.Context()), os.ErrDeadlineExceeded)
}

func TestCollector_CheckAndCollect(t *testing.T) {
	tests := map[string]struct {
		daemon     *fakeNTPD
		wantErr    string
		wantSystem bool
		wantPeer   bool
	}{
		"system and peers": {
			daemon:     fixtureNTPD(),
			wantSystem: true,
			wantPeer:   true,
		},
		"list failed": {
			daemon: &fakeNTPD{
				system:  map[string]string{"offset": "0"},
				listErr: true,
			},
			wantSystem: true,
		},
		"peer failed during discovery": {
			daemon: &fakeNTPD{
				system: map[string]string{"offset": "0"},
				assocs: []uint16{1},
			},
			wantSystem: true,
		},
		"only peer data": {
			daemon: &fakeNTPD{
				system: map[string]string{"version": "ntpd"},
				assocs: []uint16{1},
				peers:  map[uint16]map[string]string{1: {"srcadr": "203.0.113.1", "offset": "0"}},
			},
			wantPeer: true,
		},
		"client failed": {wantErr: "connect to ntpd"},
		"system failed": {daemon: &fakeNTPD{}, wantErr: "query ntpd system variables"},
		"no usable readings": {
			daemon: &fakeNTPD{
				system: map[string]string{"frequency": "- 7.734", "offset": "NaN", "stratum": "+Inf", "leap": "0"},
			},
			wantErr: "ntpd reports no usable system or peer variables",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.daemon, true)
			err := c.Check(t.Context())
			assert.Empty(t, samples(c))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, collectCycle(t.Context(), c), tc.wantErr)
				assert.Empty(t, samples(c))
				return
			}
			require.NoError(t, err)
			require.NoError(t, collectCycle(t.Context(), c))
			got := samples(c)
			assert.Equal(t, tc.wantSystem, len(got[""]) > 0)
			assert.Equal(t, tc.wantPeer, len(got["203.0.113.1"]) > 0)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, collectPeers := range map[string]bool{"system only": false, "with peers": true} {
		t.Run(name, func(t *testing.T) {
			daemon := fixtureNTPD()
			c := newTestCollector(t, daemon, collectPeers)
			require.NoError(t, c.Check(t.Context()))
			checkQueries := slices.Clone(daemon.queries)
			require.NoError(t, collectCycle(t.Context(), c))

			assert.Equal(t, fixtureSamples(collectPeers), samples(c))
			if collectPeers {
				assert.Equal(t, 1, daemon.lists)
				// With usable system variables, Check queries the peer only to discover it.
				assert.Equal(t, []uint16{1}, checkQueries)
				assert.Equal(t, []uint16{1, 1}, daemon.queries)
				collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			} else {
				assert.Zero(t, daemon.lists)
				assert.Empty(t, daemon.queries)
			}
		})
	}
}

func TestCollector_PeerSelection(t *testing.T) {
	daemon := &fakeNTPD{
		system: map[string]string{"offset": "0"},
		assocs: []uint16{1, 2, 3, 4, 5, 6, 7, 8},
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
	c := newTestCollector(t, daemon, true)
	require.NoError(t, c.Check(t.Context()))
	daemon.queries = nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, []uint16{5, 6, 7}, daemon.queries)
	assert.Equal(t, map[string]map[string]float64{
		"":            {"system_offset": 0},
		"203.0.113.1": {"peer_offset": 6000000, "peer_delay": 5000000},
		"2001:db8::1": {"peer_offset": 7000000},
	}, samples(c))

	// A reused association must not bypass discovery or update the old address.
	daemon.peers[7]["srcadr"] = "127.0.0.1"
	require.NoError(t, collectCycle(t.Context(), c))
	assert.NotContains(t, samples(c), "2001:db8::1")
	assert.NotContains(t, samples(c), "127.0.0.1")
}

func TestCollector_AbortAndRecover(t *testing.T) {
	daemon := fixtureNTPD()
	c := newTestCollector(t, daemon, true)
	require.NoError(t, collectCycle(t.Context(), c))
	first := samples(c)
	success := c.MetricStore().Read().CollectMeta().LastSuccessSeq

	system := daemon.system
	daemon.system = nil
	require.Error(t, collectCycle(t.Context(), c))
	assert.Empty(t, samples(c))
	daemon.system = system

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	daemon.onPeer = cancel
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Empty(t, samples(c))
	assert.Equal(t, success, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	daemon.onPeer = nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, first, samples(c))
}

func TestCollector_InterruptedDiscovery(t *testing.T) {
	daemon := fixtureNTPD()
	c := newTestCollector(t, daemon, true)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// Cancellation during the last association lookup must not cache an empty inventory.
	peers := daemon.peers
	daemon.peers = nil
	daemon.onPeer = cancel
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)

	daemon.peers = peers
	daemon.onPeer = nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Contains(t, samples(c), "203.0.113.1")
}

func newTestCollector(t *testing.T, daemon *fakeNTPD, collectPeers bool) *Collector {
	t.Helper()
	c := New()
	c.CollectPeers = collectPeers
	c.newClient = func(Config) (ntpdClient, error) {
		if daemon == nil {
			return nil, errors.New("dial failed")
		}
		return daemon, nil
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

// samples returns only measured fields, grouped by peer address. The system has no address.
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

// fakeNTPD answers from its variables. A nil system or a missing association fails the query.
type fakeNTPD struct {
	system  map[string]string
	assocs  []uint16
	peers   map[uint16]map[string]string
	listErr bool
	onPeer  func()
	lists   int
	queries []uint16
	closed  int
}

// fixtureNTPD answers with values adapted from ntpd 4.2.8p15 responses, with distinct host and peer poll exponents.
func fixtureNTPD() *fakeNTPD {
	return &fakeNTPD{
		system: map[string]string{
			"rootdelay": "10.385", "tc": "7", "mintc": "3", "sys_jitter": "1.648010",
			"stratum": "2", "precision": "-24", "offset": "-0.149638", "frequency": "-7.734",
			"clk_wander": "0.081", "rootdisp": "23.404", "clk_jitter": "0.626", "leap": "0",
		},
		assocs: []uint16{1},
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

// fixtureSamples returns the values that collecting from fixtureNTPD stores.
func fixtureSamples(collectPeers bool) map[string]map[string]float64 {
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
	if collectPeers {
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
	}
	return want
}

func (f *fakeNTPD) systemVariables() (map[string]string, error) {
	if f.system == nil {
		return nil, errors.New("system unavailable")
	}
	return f.system, nil
}

func (f *fakeNTPD) associations() ([]uint16, error) {
	f.lists++
	if f.listErr {
		return nil, errors.New("list unavailable")
	}
	return f.assocs, nil
}

func (f *fakeNTPD) peerVariables(assocID uint16) (map[string]string, error) {
	f.queries = append(f.queries, assocID)
	if f.onPeer != nil {
		f.onPeer()
	}
	if f.peers[assocID] == nil {
		return nil, errors.New("peer unavailable")
	}
	return f.peers[assocID], nil
}

func (f *fakeNTPD) close() { f.closed++ }

// serveNTPD answers NTP control messages with the variables of daemon on a local UDP port and returns its address.
// It only reads daemon, which must not change while it serves.
func serveNTPD(t *testing.T, daemon *fakeNTPD) string {
	t.Helper()
	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		buf := make([]byte, 1024)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			var req control.NTPControlMsgHead
			if binary.Read(bytes.NewReader(buf[:n]), binary.BigEndian, &req) != nil {
				continue
			}
			_, _ = conn.WriteTo(controlResponse(daemon, req), from)
		}
	}()

	return conn.LocalAddr().String()
}

func controlResponse(daemon *fakeNTPD, req control.NTPControlMsgHead) []byte {
	var data []byte
	switch req.GetOperation() {
	case control.OpReadStatus:
		// Unsorted, as ntpd does not promise an order.
		for _, id := range slices.Backward(daemon.assocs) {
			data = binary.BigEndian.AppendUint16(data, id)
			data = binary.BigEndian.AppendUint16(data, 0)
		}
	case control.OpReadVariables:
		vars := daemon.system
		if req.AssociationID != 0 {
			vars = daemon.peers[req.AssociationID]
		}
		var pairs []string
		for _, k := range slices.Sorted(maps.Keys(vars)) {
			pairs = append(pairs, k+"="+vars[k])
		}
		data = []byte(strings.Join(pairs, ", "))
	}

	resp := req
	resp.REMOp = control.MakeREMOp(true, false, false, int(req.GetOperation()))
	resp.Count = uint16(len(data))
	var out bytes.Buffer
	_ = binary.Write(&out, binary.BigEndian, resp)
	out.Write(data)
	return out.Bytes()
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
