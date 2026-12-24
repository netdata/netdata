// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		New(),
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Address = ""
	require.ErrorContains(t, c.Init(t.Context()), "address")
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	conn := &mockConn{
		response: readFile(t, "testdata/stats.txt"),
	}
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	assert.Empty(t, c.MetricStore().Read().HostScopes())

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		"avail":                67108831,
		"bytes":                33,
		"bytes_read":           108662,
		"bytes_written":        9761348,
		"cas_badval":           0,
		"cas_hits":             0,
		"cas_misses":           0,
		"cmd_get":              1,
		"cmd_set":              1,
		"cmd_touch":            0,
		"curr_connections":     3,
		"curr_items":           0,
		"decr_hits":            0,
		"decr_misses":          0,
		"delete_hits":          0,
		"delete_misses":        0,
		"evictions":            0,
		"get_hits":             0,
		"get_misses":           1,
		"incr_hits":            0,
		"incr_misses":          0,
		"reclaimed":            1,
		"rejected_connections": 0,
		"total_connections":    39,
		"total_items":          1,
		"touch_hits":           0,
		"touch_misses":         0,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	assert.Equal(t, 1, conn.connects)
	assert.Equal(t, 2, conn.commands)
	assert.Zero(t, conn.disconnects)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, conn.disconnects)
}

func TestCollector_PartialStats(t *testing.T) {
	for name, test := range map[string]struct {
		response string
		want     map[string]float64
	}{
		"zero used": {
			response: "STAT bytes 0\r\nSTAT limit_maxbytes 500\r\nEND\r\n",
			want:     map[string]float64{"bytes": 0, "avail": 500},
		},
		"full cache": {
			response: "STAT limit_maxbytes 500\nSTAT bytes 500\nEND\n",
			want:     map[string]float64{"bytes": 500, "avail": 0},
		},
		"limit alone is recognized but cannot measure free space": {
			response: "STAT limit_maxbytes 500\nEND\n",
			want:     map[string]float64{},
		},
		"missing limit": {
			response: "STAT bytes 72\nSTAT cmd_get 11\nEND\n",
			want:     map[string]float64{"bytes": 72, "cmd_get": 11},
		},
		"malformed usage and unrelated fields": {
			response: "STAT limit_maxbytes 500\nSTAT bytes bad\nSTAT broken\nSTAT pid 77\nSTAT curr_items 3\nEND\n",
			want:     map[string]float64{"curr_items": 3},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &mockConn{
				response: []byte(test.response),
			})
			require.NoError(t, c.Check(t.Context()))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_StatsErrors(t *testing.T) {
	for name, test := range map[string]struct {
		response    string
		connectErr  error
		commandErr  error
		wantErr     string
		disconnects int
	}{
		"connect": {connectErr: errors.New("connection failed"), wantErr: "connection failed"},
		"read after a valid field": {
			response:    "STAT bytes 42\n",
			commandErr:  errors.New("read failed"),
			wantErr:     "read failed",
			disconnects: 1,
		},
		"empty":            {wantErr: "incomplete", disconnects: 1},
		"truncated":        {response: "STAT cmd_get 99\n", wantErr: "incomplete", disconnects: 1},
		"protocol error":   {response: "STAT cmd_set 11\nERROR\r\n", wantErr: "ERROR"},
		"unexpected":       {response: "unexpected response\nEND\n", wantErr: "no recognized"},
		"no usable fields": {response: "STAT bytes bad\nSTAT uptime 42\nEND\n", wantErr: "no recognized"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, probe := range []bool{true, false} {
				conn := &mockConn{
					response:   []byte(test.response),
					connectErr: test.connectErr,
					commandErr: test.commandErr,
				}
				c := newTestCollector(t, conn)
				var err error
				if probe {
					err = c.Check(t.Context())
				} else {
					_, err = collecttest.CollectScalarSeries(c)
				}
				require.ErrorContains(t, err, test.wantErr)
				assert.Empty(t, c.MetricStore().Read().HostScopes())
				assert.Equal(t, test.disconnects, conn.disconnects)
				c.Cleanup(t.Context())
				if test.connectErr != nil {
					assert.Zero(t, conn.disconnects)
				} else {
					assert.Equal(t, 1, conn.disconnects)
				}
			}
		})
	}
}

func TestCollector_ReconnectAfterAbort(t *testing.T) {
	conn := &mockConn{
		response: []byte("STAT bytes 4\nEND\n"),
	}
	c := newTestCollector(t, conn)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	require.NoError(t, c.Collect(t.Context()))
	require.NoError(t, cycle.CommitCycleSuccess())

	conn.response = []byte("STAT bytes 12\n")
	cycle.BeginCycle()
	require.Error(t, c.Collect(t.Context()))
	cycle.AbortCycle()
	value, ok := store.Read(metrix.ReadRaw()).Value("bytes", nil)
	require.True(t, ok)
	assert.Equal(t, 4.0, value)
	assert.Equal(t, 1, conn.disconnects)

	conn.response = []byte("STAT bytes 8\nEND\n")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{"bytes": 8}, got)
	assert.Equal(t, 2, conn.connects)
}

func TestCollector_StatsGaps(t *testing.T) {
	data := readFile(t, "testdata/stats.txt")
	conn := &mockConn{
		response: data,
	}
	c := newTestCollector(t, conn)
	engine := collecttest.NewChartEngine(t, c)
	first := collecttest.CollectPlan(t, c, engine)
	var initialUpdates []chartengine.EngineAction
	for _, action := range first.Actions {
		if action.Kind() == chartengine.ActionUpdateChart {
			initialUpdates = append(initialUpdates, action)
		}
	}
	require.NotEmpty(t, initialUpdates)

	// Keep polling beyond both chart expiry and store retention with just one reported field.
	conn.response = []byte("STAT curr_items 17\nEND\n")
	for range 12 {
		plan := collecttest.CollectPlan(t, c, engine)
		var values []int64
		for _, action := range plan.Actions {
			update, ok := action.(chartengine.UpdateChartAction)
			require.True(t, ok, "unexpected action %T", action)
			for _, v := range update.Values {
				if !v.IsEmpty {
					values = append(values, v.Int64)
				}
			}
		}
		assert.Equal(t, []int64{17}, values)
	}
	conn.response = data
	recovered := collecttest.CollectPlan(t, c, engine)
	assert.ElementsMatch(t, initialUpdates, recovered.Actions)
}

func TestCollector_Canceled(t *testing.T) {
	conn := &mockConn{}
	c := newTestCollector(t, conn)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Zero(t, conn.connects)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func newTestCollector(t *testing.T, conn *mockConn) *Collector {
	t.Helper()
	c := New()
	c.newConn = func(Config) socket.Client { return conn }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type mockConn struct {
	response                        []byte
	connectErr, commandErr          error
	connects, commands, disconnects int
}

func (m *mockConn) Connect() error {
	m.connects++
	return m.connectErr
}

func (m *mockConn) Disconnect() error {
	m.disconnects++
	return nil
}

func (m *mockConn) Command(command string, process socket.Processor) error {
	m.commands++
	if command != "stats\r\n" {
		return errors.New("unexpected command")
	}
	for line := range bytes.Lines(m.response) {
		more, err := process(bytes.TrimSuffix(line, []byte("\n")))
		if err != nil || !more {
			return err
		}
	}
	return m.commandErr
}
