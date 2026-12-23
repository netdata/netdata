// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"os"
	"strconv"
	"time"

	"github.com/godbus/dbus/v5"
)

const (
	logindService          = "org.freedesktop.login1"
	logindManagerPath      = "/org/freedesktop/login1"
	logindManagerInterface = "org.freedesktop.login1.Manager"
	logindSessionInterface = "org.freedesktop.login1.Session"
	logindUserInterface    = "org.freedesktop.login1.User"
)

// logindClient calls systemd-logind over the D-Bus system bus. Connecting and every request have their own timeout.
type logindClient struct {
	conn    *dbus.Conn
	timeout time.Duration
}

func connectToLogind(ctx context.Context, timeout time.Duration) (logindConn, error) {
	conn, err := connectToSystemBus(ctx, timeout)
	if err != nil {
		return nil, err
	}
	return &logindClient{conn: conn, timeout: timeout}, nil
}

// connectToSystemBus opens a connection to the system bus and signs in. The D-Bus library waits for the bus without a
// limit, so the connection is closed when the context or the timeout ends first.
func connectToSystemBus(ctx context.Context, timeout time.Duration) (*dbus.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := dbus.SystemBusPrivate()
	if err != nil {
		return nil, err
	}
	stopWatching := context.AfterFunc(ctx, func() { _ = conn.Close() })

	err = conn.Auth([]dbus.Auth{dbus.AuthExternal(strconv.Itoa(os.Getuid()))})
	if err == nil {
		err = conn.Hello()
	}

	if !stopWatching() {
		return nil, ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *logindClient) Connected() bool { return c.conn.Connected() }

func (c *logindClient) Close() { _ = c.conn.Close() }

func (c *logindClient) ListSessions(ctx context.Context) ([]dbus.ObjectPath, error) {
	var sessions []struct {
		ID   string
		UID  uint32
		User string
		Seat string
		Path dbus.ObjectPath
	}
	if err := c.call(ctx, logindManagerPath, logindManagerInterface+".ListSessions", &sessions); err != nil {
		return nil, err
	}

	paths := make([]dbus.ObjectPath, 0, len(sessions))
	for _, session := range sessions {
		paths = append(paths, session.Path)
	}
	return paths, nil
}

func (c *logindClient) GetSessionProperties(
	ctx context.Context,
	session dbus.ObjectPath,
) (map[string]dbus.Variant, error) {
	var props map[string]dbus.Variant
	err := c.call(ctx, session, "org.freedesktop.DBus.Properties.GetAll", &props, logindSessionInterface)
	return props, err
}

func (c *logindClient) ListUsers(ctx context.Context) ([]dbus.ObjectPath, error) {
	var users []struct {
		UID  uint32
		Name string
		Path dbus.ObjectPath
	}
	if err := c.call(ctx, logindManagerPath, logindManagerInterface+".ListUsers", &users); err != nil {
		return nil, err
	}

	paths := make([]dbus.ObjectPath, 0, len(users))
	for _, user := range users {
		paths = append(paths, user.Path)
	}
	return paths, nil
}

func (c *logindClient) GetUserState(ctx context.Context, user dbus.ObjectPath) (string, error) {
	var state string
	err := c.call(ctx, user, "org.freedesktop.DBus.Properties.Get", &state, logindUserInterface, "State")
	return state, err
}

// call sends one request to logind and stores the answer in reply.
func (c *logindClient) call(ctx context.Context, path dbus.ObjectPath, method string, reply any, args ...any) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	return c.conn.Object(logindService, path).CallWithContext(ctx, method, 0, args...).Store(reply)
}
