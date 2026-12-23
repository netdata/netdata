// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/coreos/go-systemd/v22/login1"
	"github.com/godbus/dbus/v5"
)

// logindConn is the part of the logind D-Bus API that the collector uses.
type logindConn interface {
	// Connected reports whether the bus still has the connection open.
	Connected() bool
	Close()

	ListSessions(ctx context.Context) ([]login1.Session, error)
	GetSessionProperties(ctx context.Context, path dbus.ObjectPath) (map[string]dbus.Variant, error)

	ListUsers(ctx context.Context) ([]login1.User, error)
	GetUserProperty(ctx context.Context, path dbus.ObjectPath, property string) (*dbus.Variant, error)
}

// openConnection returns the current connection to logind. It opens a new one if there is none or if the bus has closed
// it, for example because the D-Bus daemon was restarted. A failed or slow request does not lead to a new connection:
// connecting has no timeout, so it could block on a bus that does not answer.
func (c *Collector) openConnection() (logindConn, error) {
	if c.conn != nil && !c.conn.Connected() {
		c.closeConnection()
	}
	if c.conn == nil {
		conn, err := c.connect(c.Timeout.Duration())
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

// systemBusConn talks to logind over the D-Bus system bus. Every request has its own timeout.
type systemBusConn struct {
	conn           *login1.Conn
	requestTimeout time.Duration
}

func connectToLogind(requestTimeout time.Duration) (logindConn, error) {
	conn, err := login1.New()
	if err != nil {
		return nil, err
	}
	return &systemBusConn{conn: conn, requestTimeout: requestTimeout}, nil
}

func (s *systemBusConn) Connected() bool { return s.conn.Connected() }

func (s *systemBusConn) Close() { s.conn.Close() }

func (s *systemBusConn) ListSessions(ctx context.Context) ([]login1.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	return s.conn.ListSessionsContext(ctx)
}

func (s *systemBusConn) GetSessionProperties(
	ctx context.Context,
	path dbus.ObjectPath,
) (map[string]dbus.Variant, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	return s.conn.GetSessionPropertiesContext(ctx, path)
}

func (s *systemBusConn) ListUsers(ctx context.Context) ([]login1.User, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	return s.conn.ListUsersContext(ctx)
}

func (s *systemBusConn) GetUserProperty(
	ctx context.Context,
	path dbus.ObjectPath,
	property string,
) (*dbus.Variant, error) {
	ctx, cancel := context.WithTimeout(ctx, s.requestTimeout)
	defer cancel()

	return s.conn.GetUserPropertyContext(ctx, path, property)
}
