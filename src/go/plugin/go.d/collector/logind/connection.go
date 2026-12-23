// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"fmt"
	"time"

	"github.com/coreos/go-systemd/v22/login1"
	"github.com/godbus/dbus/v5"
)

// logindConn is the part of the logind D-Bus API that the collector uses.
type logindConn interface {
	Close()

	ListSessions(ctx context.Context) ([]login1.Session, error)
	GetSessionProperties(ctx context.Context, path dbus.ObjectPath) (map[string]dbus.Variant, error)

	ListUsers(ctx context.Context) ([]login1.User, error)
	GetUserProperty(ctx context.Context, path dbus.ObjectPath, property string) (*dbus.Variant, error)
}

// openConnection returns the current connection to logind, or a new one if there is none.
func (c *Collector) openConnection() (logindConn, error) {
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

// systemBusConn talks to logind over the D-Bus system bus. Every request has its own timeout.
type systemBusConn struct {
	conn    *login1.Conn
	timeout time.Duration
}

func connectToLogind(timeout time.Duration) (logindConn, error) {
	conn, err := login1.New()
	if err != nil {
		return nil, err
	}
	return &systemBusConn{conn: conn, timeout: timeout}, nil
}

func (s *systemBusConn) Close() { s.conn.Close() }

func (s *systemBusConn) ListSessions(ctx context.Context) ([]login1.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	return s.conn.ListSessionsContext(ctx)
}

func (s *systemBusConn) GetSessionProperties(ctx context.Context, path dbus.ObjectPath) (map[string]dbus.Variant, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	return s.conn.GetSessionPropertiesContext(ctx, path)
}

func (s *systemBusConn) ListUsers(ctx context.Context) ([]login1.User, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	return s.conn.ListUsersContext(ctx)
}

func (s *systemBusConn) GetUserProperty(ctx context.Context, path dbus.ObjectPath, property string) (*dbus.Variant, error) {
	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	return s.conn.GetUserPropertyContext(ctx, path, property)
}
