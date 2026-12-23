// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"errors"
	"fmt"

	"github.com/godbus/dbus/v5"
)

// logindConn is the part of the logind D-Bus API that the collector uses.
type logindConn interface {
	// Connected reports whether the bus still has the connection open.
	Connected() bool
	Close()

	ListSessions(ctx context.Context) ([]dbus.ObjectPath, error)
	GetSessionProperties(ctx context.Context, session dbus.ObjectPath) (map[string]dbus.Variant, error)

	ListUsers(ctx context.Context) ([]dbus.ObjectPath, error)
	GetUserState(ctx context.Context, user dbus.ObjectPath) (string, error)
}

// openConnection returns the current connection to logind. It opens a new one if there is none or if the bus has closed
// it, for example because the D-Bus daemon was restarted. A failed or slow request does not close the connection.
func (c *Collector) openConnection(ctx context.Context) (logindConn, error) {
	if c.conn != nil && !c.conn.Connected() {
		c.closeConnection()
	}
	if c.conn == nil {
		conn, err := c.connect(ctx, c.Timeout.Duration())
		if err != nil {
			return nil, fmt.Errorf("connect to logind: %w", err)
		}
		c.conn = conn
	}
	return c.conn, nil
}

func (c *Collector) closeConnection() {
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
}

// isGone reports whether logind has no such object, because the session or user ended after logind listed it.
func isGone(err error) bool {
	dbusErr, ok := errors.AsType[dbus.Error](err)
	return ok && dbusErr.Name == "org.freedesktop.DBus.Error.UnknownObject"
}
