// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

const (
	cmdVersion   = "version"
	cmdLoadStats = "load-stats"
	cmdStatus    = "status 3" // version 3 of the format separates the fields with tabs
)

// replyEnd is the last line of a reply with several lines.
const replyEnd = "END"

// managementClient is one connection to the management interface of OpenVPN. It must not be used for another command
// after a failed one: a part of the reply can still be unread.
// https://github.com/OpenVPN/openvpn/blob/v2.6.14/doc/management-notes.txt
type managementClient struct {
	sock socket.Client
}

func newManagementClient(cfg Config) *managementClient {
	return &managementClient{
		sock: socket.New(socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		}),
	}
}

func (c *managementClient) connect() error {
	if err := c.sock.Connect(); err != nil {
		return fmt.Errorf("connect to the OpenVPN management interface: %w", err)
	}
	return nil
}

func (c *managementClient) disconnect() {
	_ = c.sock.Disconnect()
}

// queryVersion returns the version of the server, such as "OpenVPN 2.6.14 x86_64-pc-linux-gnu [SSL (OpenSSL)]".
func (c *managementClient) queryVersion() (string, error) {
	var version string
	err := c.query(cmdVersion, func(line string) (bool, error) {
		if version == "" {
			v, ok := strings.CutPrefix(line, "OpenVPN Version: ")
			if !ok {
				return false, unexpectedReply(line)
			}
			version = v
		}
		return line != replyEnd, nil
	})
	return version, err
}

func (c *managementClient) queryLoadStats() (*loadStats, error) {
	var stats *loadStats
	err := c.query(cmdLoadStats, func(line string) (bool, error) {
		var err error
		stats, err = parseLoadStats(line)
		return false, err
	})
	return stats, err
}

func (c *managementClient) queryStatus() (*serverStatus, error) {
	var parser statusParser
	err := c.query(cmdStatus, func(line string) (bool, error) {
		if line == replyEnd {
			return false, nil
		}
		return true, parser.parseLine(line)
	})
	return &parser.status, err
}

// query sends a command and calls processLine for each line of the reply, until it returns false.
func (c *managementClient) query(cmd string, processLine func(line string) (more bool, err error)) error {
	var complete bool

	err := c.sock.Command(cmd+"\n", func(bs []byte) (bool, error) {
		line := string(bs)

		switch {
		case strings.HasPrefix(line, ">"):
			// The greeting, or another real-time message. They are not part of the reply.
			return true, nil
		case strings.HasPrefix(line, "ENTER PASSWORD:"):
			// The prompt has no line end, so it gets here only when the read times out.
			return false, errors.New("the management interface requires a password, which Netdata does not support")
		case strings.HasPrefix(line, "ERROR: "):
			return false, unexpectedReply(line)
		}

		more, err := processLine(line)
		complete = !more
		return more, err
	})
	if err == nil && !complete {
		err = errors.New("the connection closed before the end of the reply")
	}
	if err != nil {
		return fmt.Errorf("%s: %w", cmd, err)
	}
	return nil
}

func unexpectedReply(line string) error {
	return fmt.Errorf("unexpected reply: %s", line)
}
