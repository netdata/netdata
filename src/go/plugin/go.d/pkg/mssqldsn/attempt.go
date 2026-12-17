// SPDX-License-Identifier: GPL-3.0-or-later

package mssqldsn

import (
	"cmp"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	mssqldb "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
)

// connect makes one connection attempt that ends with its context. The driver does not watch the context in the
// pre-login and the TLS handshake: a server that accepts the connection and never answers would block it forever.
func connect(ctx context.Context, connector *mssqldb.Connector, dialer mssqldb.Dialer) (driver.Conn, error) {
	a := &attempt{
		dialer: dialer,
	}
	stop := context.AfterFunc(ctx, a.end)

	c := *connector // attempts can run at the same time, and each one closes only its own connections
	c.Dialer = a
	conn, err := c.Connect(ctx)
	if stop() {
		return conn, err
	}

	if err == nil {
		_ = conn.Close() // the context ended right after the login
		return nil, ctx.Err()
	}
	if errors.Is(err, ctx.Err()) {
		return nil, err
	}
	return nil, fmt.Errorf("%w: %w", ctx.Err(), err)
}

// attempt is the dialer of one connection attempt. The driver can dial several times in an attempt: every address of
// the server, some of them at the same time, SQL Server Browser and the failover partner.
type attempt struct {
	dialer mssqldb.Dialer

	mu    sync.Mutex
	conns []net.Conn
	ended bool
}

func (a *attempt) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := a.dialer.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ended {
		_ = conn.Close()
		return nil, net.ErrClosed
	}
	a.conns = append(a.conns, conn)
	return conn, nil
}

func (a *attempt) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ended = true
	for _, conn := range a.conns {
		_ = conn.Close()
	}
}

// newDialer returns the dialer that the driver uses by default.
func newDialer(config msdsn.Config) *net.Dialer {
	return &net.Dialer{
		KeepAlive: cmp.Or(config.KeepAlive, 30*time.Second),
	}
}
