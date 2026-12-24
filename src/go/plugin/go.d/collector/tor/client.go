// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// https://spec.torproject.org/control-spec/index.html
// https://github.com/torproject/stem/blob/master/stem/control.py

// The socket applies separate deadlines to writing QUIT and reading its reply.
// Keep shutdown within one second even when polling has a long timeout.
const quitTimeout = 500 * time.Millisecond

func newControlConn(conf Config) *torControlClient {
	return &torControlClient{
		password: conf.Password,
		conn: socket.New(socket.Config{
			Address: conf.Address,
			Timeout: conf.Timeout.Duration(),
		}),
	}
}

type torControlClient struct {
	password string
	conn     *socket.Socket
}

func (c *torControlClient) connect() error {
	if err := c.conn.Connect(); err != nil {
		return err
	}

	if err := c.authenticate(); err != nil {
		_ = c.conn.Disconnect()
		return err
	}
	return nil
}

func (c *torControlClient) authenticate() error {
	// https://spec.torproject.org/control-spec/commands.html#authenticate

	cmd := "AUTHENTICATE"
	if c.password != "" {
		cmd = fmt.Sprintf("%s \"%s\"", cmd, c.password)
	}

	var s string
	err := c.conn.Command(cmd+"\n", func(bs []byte) (bool, error) {
		s = string(bs)
		return false, nil
	})
	if err != nil {
		return fmt.Errorf("authentication failed: %v", err)
	}
	if !strings.HasPrefix(s, "250") {
		return fmt.Errorf("authentication failed: %s", s)
	}
	return nil
}

func (c *torControlClient) disconnect() {
	// https://spec.torproject.org/control-spec/commands.html#quit

	c.conn.Timeout = quitTimeout
	_ = c.conn.Command("QUIT\n", func(bs []byte) (bool, error) { return false, nil })
	_ = c.conn.Disconnect()
}

func (c *torControlClient) getInfo() (serverInfo, error) {
	// https://spec.torproject.org/control-spec/commands.html#getinfo
	var info serverInfo
	var complete bool
	err := c.conn.Command("GETINFO traffic/read traffic/written uptime\n", func(bs []byte) (bool, error) {
		line := string(bs)
		if data, ok := strings.CutPrefix(line, "250-"); ok {
			return true, info.parseLine(data)
		}
		if !strings.HasPrefix(line, "250 ") {
			return false, errors.New(line)
		}
		complete = line == "250 OK"
		return false, nil
	})
	if err != nil {
		return serverInfo{}, err
	}
	if !complete {
		return serverInfo{}, errors.New("incomplete reply")
	}
	return info, nil
}
