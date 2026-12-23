// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/coreos/go-systemd/v22/login1"
	"github.com/godbus/dbus/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)

	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_ReusesConnectionUntilCleanup(t *testing.T) {
	c, conns := newTestCollectorWithNewConns(t)

	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	require.Empty(t, *conns, "Init must not connect")

	require.NoError(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Len(t, *conns, 1)

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, (*conns)[0].closed)

	require.NoError(t, c.Check(t.Context()))
	assert.Len(t, *conns, 2)
}

func TestCollector_ReconnectsAfterBusDropsConnection(t *testing.T) {
	c, conns := newTestCollectorWithNewConns(t)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	(*conns)[0].dropped = true
	_, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	require.Len(t, *conns, 2)
	assert.Equal(t, 1, (*conns)[0].closed)
	assert.Zero(t, (*conns)[1].closed)
}

func TestCollector_KeepsConnectionAfterFailedRequest(t *testing.T) {
	c, conns := newTestCollectorWithNewConns(t)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	(*conns)[0].listSessionsErr = context.DeadlineExceeded
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, context.DeadlineExceeded)

	(*conns)[0].listSessionsErr = nil
	_, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Len(t, *conns, 1)
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		conn *mockConn
		want map[string]float64
	}{
		"every session type and state": {
			conn: &mockConn{
				sessions: map[dbus.ObjectPath]map[string]dbus.Variant{
					"/s1": sessionProps(true, "tty", "online"),
					"/s2": sessionProps(true, "wayland", "online"),
					"/s3": sessionProps(false, "x11", "active"),
					"/s4": sessionProps(false, "mir", "active"),
					"/s5": sessionProps(false, "wayland", "active"),
					"/s6": sessionProps(false, "unspecified", "closing"),
					"/s7": sessionProps(false, "web", "opening"),
				},
			},
			want: withCounts(map[string]float64{
				"sessions_remote":         2,
				"sessions_local":          5,
				"sessions_type_console":   1,
				"sessions_type_graphical": 4,
				"sessions_type_other":     2,
				"sessions_state_online":   2,
				"sessions_state_active":   3,
				"sessions_state_closing":  1,
			}),
		},
		"every user state": {
			conn: &mockConn{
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
					"/u16": "opening",
				},
			},
			want: withCounts(map[string]float64{
				"users_state_offline":   1,
				"users_state_closing":   2,
				"users_state_online":    3,
				"users_state_lingering": 4,
				"users_state_active":    5,
			}),
		},
		"sessions and users that end during the poll": {
			conn: &mockConn{
				sessions: map[dbus.ObjectPath]map[string]dbus.Variant{"/s1": sessionProps(true, "tty", "active")},
				users:    map[dbus.ObjectPath]string{"/u1": "active"},

				endedSessions: []dbus.ObjectPath{"/s2", "/s3"},
				endedUsers:    []dbus.ObjectPath{"/u2", "/u3"},
			},
			want: oneUserCounts(),
		},
		"no sessions and no users": {
			conn: &mockConn{},
			want: withCounts(nil),
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, test.conn)
			require.NoError(t, c.Check(t.Context()))

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			assert.Equal(t, test.want, got)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_FailsWhenLogindCannotBeRead(t *testing.T) {
	tests := map[string]struct {
		breakConn func(*mockConn)
	}{
		"connect":                {breakConn: func(m *mockConn) { m.connectErr = errBus }},
		"list sessions":          {breakConn: func(m *mockConn) { m.listSessionsErr = errBus }},
		"get session properties": {breakConn: func(m *mockConn) { m.sessionPropsErr = errBus }},
		"list users":             {breakConn: func(m *mockConn) { m.listUsersErr = errBus }},
		"get user state":         {breakConn: func(m *mockConn) { m.userStateErr = errBus }},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newMockConnWithOneUser()
			c := newTestCollector(t, conn)

			test.breakConn(conn)
			require.ErrorIs(t, c.Check(t.Context()), errBus)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorIs(t, err, errBus)
			assert.Zero(t, c.MetricStore().Read(metrix.ReadRaw()).CollectMeta().LastSuccessSeq)

			*conn = *newMockConnWithOneUser()
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, oneUserCounts(), got)
		})
	}
}

// Only an object that no longer exists may be left out of the counts.
func TestCollector_FailsOnOtherDBusErrorReplies(t *testing.T) {
	noReply := dbus.Error{Name: "org.freedesktop.DBus.Error.NoReply", Body: []any{"no reply"}}
	tests := map[string]struct {
		breakConn func(*mockConn)
	}{
		"get session properties": {breakConn: func(m *mockConn) { m.sessionPropsErr = noReply }},
		"get user state":         {breakConn: func(m *mockConn) { m.userStateErr = noReply }},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			conn := newMockConnWithOneUser()
			test.breakConn(conn)
			c := newTestCollector(t, conn)

			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, name+": no reply")
		})
	}
}

// The session counts of a poll that then fails to read the users must not reach the charts.
func TestCollector_FailedPollPublishesNothing(t *testing.T) {
	conn := newMockConnWithOneUser()
	c := newTestCollector(t, conn)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	conn.sessions = nil
	conn.userStateErr = errBus
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorIs(t, err, errBus)

	_, fresh := c.MetricStore().Read().Value("sessions_remote", nil)
	assert.False(t, fresh)
	last, ok := c.MetricStore().Read(metrix.ReadRaw()).Value("sessions_remote", nil)
	require.True(t, ok)
	assert.Equal(t, float64(1), last)
}

func TestCollector_StopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	conn := newMockConnWithOneUser()
	conn.onListUsers = cancel
	c := newTestCollector(t, conn)

	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()

	require.ErrorIs(t, err, context.Canceled)
}

func newTestCollector(t *testing.T, conn *mockConn) *Collector {
	t.Helper()

	c := New()
	c.connect = func(time.Duration) (logindConn, error) {
		if conn.connectErr != nil {
			return nil, conn.connectErr
		}
		return conn, nil
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// newTestCollectorWithNewConns returns a collector whose every connection is a new mock, and the mocks opened so far.
func newTestCollectorWithNewConns(t *testing.T) (*Collector, *[]*mockConn) {
	t.Helper()

	var conns []*mockConn
	c := New()
	c.connect = func(time.Duration) (logindConn, error) {
		conn := &mockConn{}
		conns = append(conns, conn)
		return conn, nil
	}
	return c, &conns
}

// withCounts returns every metric the collector writes: the given counts, and zero for the others.
func withCounts(counts map[string]float64) map[string]float64 {
	all := map[string]float64{
		"sessions_remote":         0,
		"sessions_local":          0,
		"sessions_type_console":   0,
		"sessions_type_graphical": 0,
		"sessions_type_other":     0,
		"sessions_state_online":   0,
		"sessions_state_active":   0,
		"sessions_state_closing":  0,
		"users_state_offline":     0,
		"users_state_lingering":   0,
		"users_state_online":      0,
		"users_state_active":      0,
		"users_state_closing":     0,
	}
	maps.Copy(all, counts)
	return all
}

func newMockConnWithOneUser() *mockConn {
	return &mockConn{
		sessions: map[dbus.ObjectPath]map[string]dbus.Variant{"/s1": sessionProps(true, "tty", "active")},
		users:    map[dbus.ObjectPath]string{"/u1": "active"},
	}
}

func oneUserCounts() map[string]float64 {
	return withCounts(map[string]float64{
		"sessions_remote":       1,
		"sessions_type_console": 1,
		"sessions_state_active": 1,
		"users_state_active":    1,
	})
}

func sessionProps(remote bool, typ, state string) map[string]dbus.Variant {
	return map[string]dbus.Variant{
		"Remote": dbus.MakeVariant(remote),
		"Type":   dbus.MakeVariant(typ),
		"State":  dbus.MakeVariant(state),
	}
}

var errBus = errors.New("mock D-Bus error")

type mockConn struct {
	sessions map[dbus.ObjectPath]map[string]dbus.Variant
	users    map[dbus.ObjectPath]string

	// These are in the lists, but logind has already removed their objects.
	endedSessions []dbus.ObjectPath
	endedUsers    []dbus.ObjectPath

	connectErr      error
	listSessionsErr error
	sessionPropsErr error
	listUsersErr    error
	userStateErr    error

	onListUsers func()
	dropped     bool // the bus has closed the connection
	closed      int
}

func (m *mockConn) Connected() bool { return !m.dropped }

func (m *mockConn) Close() { m.closed++ }

// requestErr returns the error of a request that does not reach logind, or the given one.
func (m *mockConn) requestErr(ctx context.Context, err error) error {
	if m.dropped {
		return dbus.ErrClosed
	}
	return cmp.Or(ctx.Err(), err)
}

func (m *mockConn) ListSessions(ctx context.Context) ([]login1.Session, error) {
	if err := m.requestErr(ctx, m.listSessionsErr); err != nil {
		return nil, err
	}
	var sessions []login1.Session
	for _, path := range slices.AppendSeq(slices.Clone(m.endedSessions), maps.Keys(m.sessions)) {
		sessions = append(sessions, login1.Session{Path: path})
	}
	return sessions, nil
}

func (m *mockConn) GetSessionProperties(ctx context.Context, path dbus.ObjectPath) (map[string]dbus.Variant, error) {
	if err := m.requestErr(ctx, m.sessionPropsErr); err != nil {
		return nil, err
	}
	props, ok := m.sessions[path]
	if !ok {
		return nil, unknownObject(path)
	}
	return props, nil
}

func (m *mockConn) ListUsers(ctx context.Context) ([]login1.User, error) {
	if m.onListUsers != nil {
		m.onListUsers()
	}
	if err := m.requestErr(ctx, m.listUsersErr); err != nil {
		return nil, err
	}
	var users []login1.User
	for _, path := range slices.AppendSeq(slices.Clone(m.endedUsers), maps.Keys(m.users)) {
		users = append(users, login1.User{Path: path})
	}
	return users, nil
}

func (m *mockConn) GetUserProperty(ctx context.Context, path dbus.ObjectPath, property string) (*dbus.Variant, error) {
	if err := m.requestErr(ctx, m.userStateErr); err != nil {
		return nil, err
	}
	state, ok := m.users[path]
	if !ok {
		return nil, unknownObject(path)
	}
	if property != "State" {
		return nil, fmt.Errorf("unexpected user property %q", property)
	}
	v := dbus.MakeVariant(state)
	return &v, nil
}

// unknownObject is the reply of the D-Bus library in logind to a request for an object that does not exist.
func unknownObject(path dbus.ObjectPath) error {
	return dbus.Error{
		Name: "org.freedesktop.DBus.Error.UnknownObject",
		Body: []any{fmt.Sprintf("Unknown object '%s'.", path)},
	}
}
