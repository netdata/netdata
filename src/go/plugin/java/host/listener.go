// SPDX-License-Identifier: GPL-3.0-or-later

package host

import (
	"context"
	"net"
	"sync"

	"github.com/netdata/netdata/go/plugins/plugin/java/internal/peercred"
)

// accountListener accepts connections of accounts that run a JVM with the agent. It
// closes any other connection before the HTTP server reads from it, and never one
// that it has accepted.
type accountListener struct {
	net.Listener
	lookup peercred.Lookup
	// limit returns how many connections an account can have.
	limit func(account uint32, wanted int) int
	// refused takes the account of a connection for which there is no room.
	refused func(account uint32)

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

func newAccountListener(
	listener net.Listener,
	lookup peercred.Lookup,
	limit func(account uint32, wanted int) int,
	refused func(account uint32),
) *accountListener {
	return &accountListener{
		Listener: listener,
		lookup:   lookup,
		limit:    limit,
		refused:  refused,
		open:     make(map[uint32]int),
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
	if err != nil {
		return nil
	}
	total, open := l.count(account)
	limit := l.limit(account, open+1)
	switch {
	case limit <= open && limit < maxAccountConns:
		// More connections than the JVMs of the account need.
		return nil
	case total >= maxReceiverConns || open >= limit:
		l.refused(account)
		return nil
	}
	l.enter(account)
	return &accountConn{
		Conn:    conn,
		account: account,
		release: sync.OnceFunc(func() { l.leave(account) }),
	}
}

// count returns the open connections. Only Accept adds some.
func (l *accountListener) count(account uint32) (total, open int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.total, l.open[account]
}

func (l *accountListener) enter(account uint32) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.total++
	l.open[account]++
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
