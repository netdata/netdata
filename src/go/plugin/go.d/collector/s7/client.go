// SPDX-License-Identifier: GPL-3.0-or-later

package s7

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"syscall"

	"github.com/robinson/gos7"
)

// connectionOP asks for an operator panel connection. A controller reserves those for monitoring, apart from the ones
// that engineers need for programming.
const connectionOP = 2

// client is what the collector may do to a controller. It has no write and no start or stop operation on purpose: a
// PLC drives machines.
type client interface {
	Connect(ctx context.Context) error
	Close() error
	Read(area area, db, start int, data []byte) error
	// Running reports whether the CPU executes its program.
	Running() (bool, error)
}

type s7Client struct {
	handler *gos7.TCPClientHandler
	client  gos7.Client
}

func newClient(cfg Config) client {
	addr := cfg.Address
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(strings.Trim(addr, "[]"), defaultPort)
	}
	handler := gos7.NewTCPClientHandlerWithConnectType(addr, cfg.Rack, cfg.Slot, connectionOP)
	handler.Timeout = cfg.Timeout.Duration()
	// The collector owns the connection. The library would close it between two polls that are far apart.
	handler.IdleTimeout = 0
	return &s7Client{
		handler: handler,
		client:  gos7.NewClient(handler),
	}
}

func (c *s7Client) Connect(ctx context.Context) error { return c.handler.ConnectContext(ctx) }

func (c *s7Client) Close() error { return c.handler.Close() }

func (c *s7Client) Read(area area, db, start int, data []byte) error {
	switch area {
	case areaInput:
		return c.client.AGReadEB(start, len(data), data)
	case areaOutput:
		return c.client.AGReadAB(start, len(data), data)
	case areaMerker:
		return c.client.AGReadMB(start, len(data), data)
	}
	return c.client.AGReadDB(db, start, len(data), data)
}

const cpuRun = 8

func (c *s7Client) Running() (bool, error) {
	status, err := c.client.PLCGetStatus()
	return status == cpuRun, err
}

// isConnectionError tells a lost connection from an answer that refuses the request.
func isConnectionError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) || isStaleConnection(err)
}

// isStaleConnection reports whether the other side closed the connection. A timeout is not that: a controller that is
// slow to answer must not get the same request twice.
func isStaleConnection(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}
