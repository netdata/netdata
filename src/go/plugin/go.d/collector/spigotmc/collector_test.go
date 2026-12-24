// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

const (
	tpsReply = `
§6TPS from last 1m, 5m, 15m: §a*19.987, §a*18.5, §a*20.0
§6Current Memory Usage: §a332/392 mb (Max: 6008 mb)
`
	listReply = "There are 4 of a max 50 players online: player1, player2, player3, player4"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestArtifacts(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	template := New().ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)

	// The DynCfg form enables detection retries by default. File jobs opt in.
	collecttest.AssertConfigSchemaDefaults(
		t,
		collectorapi.DefaultRegistry["spigotmc"],
		New().Config,
		"autodetection_retry",
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	assert.ErrorContains(t, c.Init(t.Context()), "password")
	c.Password = "fixture"
	require.NoError(t, c.Init(t.Context()))
	c.Address = ""
	assert.ErrorContains(t, c.Init(t.Context()), "address")
}

func TestCollector_Collect(t *testing.T) {
	for name, test := range map[string]struct {
		list    string
		players float64
	}{
		"plain": {
			list:    listReply,
			players: 4,
		},
		"hidden players": {
			list:    "§6There are §c3§6/§c1§6 out of maximum §c50§6 players online.",
			players: 4,
		},
		"localized": {
			list:    "§6当前有 §c8§6 个玩家在线,最大在线人数为 §c50§6 个玩家.",
			players: 8,
		},
		"empty server": {
			list:    "There are 0 of a max 50 players online:",
			players: 0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &mockRcon{
				tps:  tpsReply,
				list: listReply,
			}
			c := newTestCollector(t, conn)
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			conn.list = test.list
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]float64{
				"players":   test.players,
				"tps_1min":  1998,
				"tps_5min":  1850,
				"tps_15min": 2000,
				"mem_used":  348127232,
				"mem_alloc": 411041792,
			}, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			assert.Equal(t, 1, conn.connects)
			assert.Zero(t, conn.disconnects)
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.Equal(t, 1, conn.disconnects)
		})
	}
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, test := range map[string]struct {
		conn    mockRcon
		wantErr string
	}{
		"connect": {
			conn: mockRcon{
				connectErr: errors.New("connection refused"),
			},
			wantErr: "connection refused",
		},
		"tps query": {
			conn: mockRcon{
				tpsErr: errors.New("read error"),
			},
			wantErr: "read error",
		},
		"empty tps": {
			wantErr: "empty response",
		},
		"unexpected tps": {
			conn: mockRcon{
				tps: "unknown command",
			},
			wantErr: "regexp does not match",
		},
		"list query": {
			conn: mockRcon{
				tps:     tpsReply,
				listErr: errors.New("write error"),
			},
			wantErr: "write error",
		},
		"empty list": {
			conn: mockRcon{
				tps: tpsReply,
			},
			wantErr: "empty response",
		},
		"unexpected list": {
			conn: mockRcon{
				tps:  tpsReply,
				list: "unknown command",
			},
			wantErr: "regexp does not match",
		},
	} {
		t.Run(name, func(t *testing.T) {
			conn := &test.conn
			c := newTestCollector(t, conn)
			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
			assert.Equal(t, 2, conn.connects)
			if conn.connectErr == nil {
				assert.Equal(t, 2, conn.disconnects)
			} else {
				assert.Zero(t, conn.disconnects)
			}
		})
	}
}

func TestCollector_ReconnectAfterListFailure(t *testing.T) {
	conn := &mockRcon{
		tps:  tpsReply,
		list: listReply,
	}
	c := newTestCollector(t, conn)
	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)

	conn.tps = "TPS: 10.0, 11.0, 12.0\nCurrent Memory Usage: 222/392 mb (Max: 6008 mb)"
	conn.listErr = errors.New("connection lost")
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, conn.listErr)
	assert.Equal(t, 1, conn.disconnects)

	// The failed second command must leave the previous committed TPS intact.
	value, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("tps_1min", nil)
	require.True(t, ok)
	assert.Equal(t, 1998.0, value)

	conn.listErr = nil
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, 2, conn.connects)
	value, ok = c.MetricStore().Read().Value("tps_1min", nil)
	require.True(t, ok)
	assert.Equal(t, 1000.0, value)
}

func TestCollector_Canceled(t *testing.T) {
	for name, test := range map[string]struct {
		cancelOnConnect bool
		wantConnects    int
	}{
		"before connecting": {},
		"during connection": {
			cancelOnConnect: true,
			wantConnects:    1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn := &mockRcon{}
			if test.cancelOnConnect {
				conn.onConnect = cancel
			} else {
				cancel()
			}
			c := newTestCollector(t, conn)
			store, ok := metrix.AsCycleManagedStore(c.MetricStore())
			require.True(t, ok)
			cycle := store.CycleController()
			cycle.BeginCycle()
			defer cycle.AbortCycle()
			assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
			assert.Equal(t, test.wantConnects, conn.connects)
			assert.Zero(t, conn.tpsQueries)
		})
	}
}

func newTestCollector(t *testing.T, conn *mockRcon) *Collector {
	t.Helper()
	c := New()
	c.Password = "fixture"
	c.newConn = func(Config) rconConn { return conn }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type mockRcon struct {
	onConnect                         func()
	connects, disconnects, tpsQueries int
	tps, list                         string
	connectErr, tpsErr, listErr       error
}

func (m *mockRcon) connect() error {
	m.connects++
	if m.onConnect != nil {
		m.onConnect()
	}
	return m.connectErr
}

func (m *mockRcon) disconnect() error {
	m.disconnects++
	return nil
}

func (m *mockRcon) queryTps() (string, error) {
	m.tpsQueries++
	return m.tps, m.tpsErr
}

func (m *mockRcon) queryList() (string, error) { return m.list, m.listErr }
