// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"context"
	"net"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/java/collector/java/internal/peercred"
)

const (
	maxReceiverConns = 16
	// maxAccountConns leaves room for others when a monitored account holds idle
	// connections. It fits all monitored JVMs of one account.
	maxAccountConns = 8
)

// accountListener accepts connections of accounts that run a monitored JVM. It
// closes any other connection before the HTTP server reads from it.
type accountListener struct {
	net.Listener
	lookup    peercred.Lookup
	monitored func(account uint32) bool

	mu    sync.Mutex
	open  map[uint32]int
	total int
}

// accountConn is a connection whose client belongs to a known account.
type accountConn struct {
	net.Conn
	account uint32
	release func()
}

func newAccountListener(listener net.Listener, lookup peercred.Lookup, monitored func(uint32) bool) *accountListener {
	return &accountListener{
		Listener:  listener,
		lookup:    lookup,
		monitored: monitored,
		open:      make(map[uint32]int),
	}
}

func (l *accountListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if accepted := l.admit(conn); accepted != nil {
			return accepted, nil
		}
		_ = conn.Close()
	}
}

// admit returns nil for a connection to refuse.
func (l *accountListener) admit(conn net.Conn) net.Conn {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return nil
	}
	account, err := l.lookup(tcp)
	if err != nil || !l.monitored(account) {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.total >= maxReceiverConns || l.open[account] >= maxAccountConns {
		return nil
	}
	l.total++
	l.open[account]++
	return &accountConn{
		Conn:    conn,
		account: account,
		release: sync.OnceFunc(func() { l.leave(account) }),
	}
}

func (l *accountListener) leave(account uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total--
	l.open[account]--
	if l.open[account] == 0 {
		delete(l.open, account)
	}
}

func (c *accountConn) Close() error {
	c.release()
	return c.Conn.Close()
}

type accountKey struct{}

func withAccount(ctx context.Context, conn net.Conn) context.Context {
	return context.WithValue(ctx, accountKey{}, conn.(*accountConn).account)
}
