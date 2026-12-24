// SPDX-License-Identifier: GPL-3.0-or-later

package spigotmc

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/gorcon/rcon"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// rconClient runs commands of a Minecraft server over one RCON connection. It opens the connection for the first
// command and keeps it, because the server writes a line to its log for every new one.
type rconClient struct {
	address  string
	password string
	timeout  time.Duration

	conn *rcon.Conn // nil while disconnected
}

func newRCONClient(cfg Config) *rconClient {
	return &rconClient{
		address:  cfg.Address,
		password: cfg.Password,
		timeout:  cfg.Timeout.Duration(),
	}
}

// execute returns the reply to a command. After a failed command, the next one opens a new connection.
func (c *rconClient) execute(ctx context.Context, command string) (string, error) {
	if err := c.connect(ctx); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}

	reply, err := c.conn.Execute(command)
	if err != nil {
		c.disconnect()
		return "", fmt.Errorf("command '%s': %w", command, err)
	}
	return reply, nil
}

func (c *rconClient) connect(ctx context.Context) error {
	if c.conn != nil {
		return nil
	}

	dialer := net.Dialer{Timeout: c.timeout}
	tcpConn, err := dialer.DialContext(ctx, "tcp", c.address)
	if err != nil {
		return fmt.Errorf("connect to the RCON port: %w", err)
	}

	conn, err := rcon.Open(tcpConn, c.password, rcon.SetDeadline(c.timeout))
	if errors.Is(err, rcon.ErrAuthFailed) {
		return dyncfg.NewPublicError("the server rejected the RCON password", err)
	}
	if err != nil {
		return fmt.Errorf("log in to RCON: %w", err)
	}
	c.conn = conn
	return nil
}

func (c *rconClient) disconnect() {
	if c.conn != nil {
		_ = c.conn.Close()
		c.conn = nil
	}
}
