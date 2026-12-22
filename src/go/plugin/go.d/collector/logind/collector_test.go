// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/coreos/go-systemd/v22/login1"
	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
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

	c := New()
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["logind"], c.Config)
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, c.ChartTemplateYAML(), nil)
}

func TestCollector_InitAndCleanup(t *testing.T) {
	c := New()
	var connections []*mockConn
	c.newLogindConn = func(Config) (logindConnection, error) {
		conn := &mockConn{}
		connections = append(connections, conn)
		return conn, nil
	}

	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	require.Empty(t, connections)

	require.NoError(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Len(t, connections, 1)
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, connections[0].closes)

	require.NoError(t, c.Check(t.Context()))
	require.Len(t, connections, 2)
	c.Cleanup(t.Context())
	assert.Equal(t, 1, connections[1].closes)
}

func TestCollector_Collect(t *testing.T) {
	conn := &mockConn{
		sessions: map[dbus.ObjectPath]map[string]dbus.Variant{
			"/s1": sessionProperties(true, "tty", "online"),
			"/s2": sessionProperties(true, "wayland", "online"),
			"/s3": sessionProperties(false, "x11", "active"),
			"/s4": sessionProperties(false, "mir", "active"),
			"/s5": sessionProperties(false, "wayland", "active"),
			"/s6": sessionProperties(false, "unspecified", "closing"),
			"/s7": sessionProperties(false, "unknown", "opening"),
			"/s8": {},
		},
		users: map[dbus.ObjectPath]string{
			"/u1":  "offline",
			"/u2":  "closing",
			"/u3":  "closing",
			"/u4":  "online",
			"/u5":  "online",
			"/u6":  "online",
			"/u7":  "lingering",
			"/u8":  "lingering",
			"/u9":  "lingering",
			"/u10": "lingering",
			"/u11": "active",
			"/u12": "active",
			"/u13": "active",
			"/u14": "active",
			"/u15": "active",
			"/u16": "unknown",
		},
	}
	c := newTestCollector(t, conn)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := map[string]float64{
		"sessions_local":          6,
		"sessions_remote":         2,
		"sessions_state_active":   3,
		"sessions_state_closing":  1,
		"sessions_state_online":   2,
		"sessions_type_console":   1,
		"sessions_type_graphical": 4,
		"sessions_type_other":     2,
		"users_state_active":      5,
		"users_state_closing":     2,
		"users_state_lingering":   4,
		"users_state_offline":     1,
		"users_state_online":      3,
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// A failed user read must not publish the session counts from the same poll.
	conn.sessions = nil
	conn.userStateErr = errBus
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, errBus)
	_, fresh := c.MetricStore().Read().Value("sessions_remote", nil)
	assert.False(t, fresh)
	last, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("sessions_remote", nil)
	require.True(t, ok)
	assert.Equal(t, want["sessions_remote"], last)

	// A successful empty poll must reset every count, including previously active states.
	conn.userStateErr = nil
	conn.users = nil
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	for name := range want {
		want[name] = 0
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	for name, fail := range map[string]func(*mockConn){
		"connect":                func(m *mockConn) { m.connectErr = errBus },
		"list sessions":          func(m *mockConn) { m.listSessionsErr = errBus },
		"get session properties": func(m *mockConn) { m.sessionPropsErr = errBus },
		"list users":             func(m *mockConn) { m.listUsersErr = errBus },
		"get user state":         func(m *mockConn) { m.userStateErr = errBus },
	} {
		t.Run(name, func(t *testing.T) {
			conn := &mockConn{
				sessions: map[dbus.ObjectPath]map[string]dbus.Variant{
					"/s1": sessionProperties(true, "tty", "online"),
				},
				users: map[dbus.ObjectPath]string{"/u1": "active"},
			}
			fail(conn)
			c := newTestCollector(t, conn)
			require.ErrorIs(t, c.Check(t.Context()), errBus)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorIs(t, err, errBus)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)

			*conn = mockConn{}
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			require.Contains(t, got, "sessions_remote")
			assert.Zero(t, got["sessions_remote"])
		})
	}
}

func TestCollector_CanceledDuringCollection(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := &mockConn{
		users: map[dbus.ObjectPath]string{"/u1": "active"},
		onListUsers: func(request context.Context) {
			cancel()
			assert.ErrorIs(t, request.Err(), context.Canceled)
		},
	}
	c := newTestCollector(t, conn)
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func newTestCollector(t *testing.T, conn *mockConn) *Collector {
	t.Helper()
	c := New()
	c.newLogindConn = func(Config) (logindConnection, error) {
		if conn.connectErr != nil {
			return nil, conn.connectErr
		}
		return conn, nil
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

func sessionProperties(remote bool, typ, state string) map[string]dbus.Variant {
	return map[string]dbus.Variant{
		"Remote": dbus.MakeVariant(remote),
		"Type":   dbus.MakeVariant(typ),
		"State":  dbus.MakeVariant(state),
	}
}

var errBus = errors.New("D-Bus unavailable")

type mockConn struct {
	sessions map[dbus.ObjectPath]map[string]dbus.Variant
	users    map[dbus.ObjectPath]string

	connectErr      error
	listSessionsErr error
	sessionPropsErr error
	listUsersErr    error
	userStateErr    error
	onListUsers     func(context.Context)
	closes          int
}

func (m *mockConn) Close() {
	m.closes++
}

func (m *mockConn) ListSessions(context.Context) ([]login1.Session, error) {
	var sessions []login1.Session
	for path := range m.sessions {
		sessions = append(sessions, login1.Session{Path: path})
	}
	return sessions, m.listSessionsErr
}

func (m *mockConn) GetSessionProperties(_ context.Context, path dbus.ObjectPath) (map[string]dbus.Variant, error) {
	props, ok := m.sessions[path]
	if !ok {
		return nil, errors.New("session not found")
	}
	return props, m.sessionPropsErr
}

func (m *mockConn) ListUsers(ctx context.Context) ([]login1.User, error) {
	if m.onListUsers != nil {
		m.onListUsers(ctx)
	}
	var users []login1.User
	for path := range m.users {
		users = append(users, login1.User{Path: path})
	}
	return users, m.listUsersErr
}

func (m *mockConn) GetUserProperty(ctx context.Context, path dbus.ObjectPath, property string) (*dbus.Variant, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state, ok := m.users[path]
	if !ok || property != "State" {
		return nil, errors.New("user property not found")
	}
	v := dbus.MakeVariant(state)
	return &v, m.userStateErr
}
