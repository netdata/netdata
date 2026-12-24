// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// controlClient is one connection to the control port of Tor. It must not be used for another command after a failed
// one: a part of the reply can still be unread.
// https://spec.torproject.org/control-spec/
type controlClient struct {
	password string
	sock     socket.Client
}

func newControlClient(cfg Config) *controlClient {
	return &controlClient{
		password: cfg.Password,
		sock: socket.New(socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		}),
	}
}

// connect opens the connection and authenticates on it.
func (c *controlClient) connect() error {
	if err := c.sock.Connect(); err != nil {
		return fmt.Errorf("connect to the Tor control port: %w", err)
	}
	if err := c.authenticate(); err != nil {
		c.disconnect()
		return err
	}
	return nil
}

func (c *controlClient) disconnect() {
	_ = c.sock.Disconnect()
}

func (c *controlClient) getServerInfo() (*serverInfo, error) {
	lines, err := c.query(cmdServerInfo)
	if err != nil {
		return nil, err
	}
	return parseServerInfo(lines)
}

// authenticate must be the first command of a connection, also when Tor requires no authentication.
func (c *controlClient) authenticate() error {
	cmd := "AUTHENTICATE"
	if c.password != "" {
		cmd += " " + quoteString(c.password)
	}

	_, err := c.query(cmd)
	if err == nil {
		return nil
	}

	reply, ok := errors.AsType[replyError](err)
	if !ok || !strings.HasPrefix(string(reply), "515 ") {
		return fmt.Errorf("AUTHENTICATE: %w", err)
	}

	// Only the public message stays in the log of a job that takes its password from a secret reference.
	message := "Tor rejected the password"
	if c.password == "" {
		message = "Tor requires authentication, and the job has no password"
	}
	return fmt.Errorf("%w: %s", dyncfg.NewPublicError(message, err), string(reply))
}

// replyError is the status line of a command that failed, such as `552 Unrecognized key "uptime"`.
type replyError string

func (e replyError) Error() string { return "unexpected reply: " + string(e) }

// query sends a command and returns the data lines of its reply, without their "250-". The status line comes last.
func (c *controlClient) query(cmd string) ([]string, error) {
	var lines []string
	var status string

	err := c.sock.Command(cmd+"\r\n", func(bs []byte) (bool, error) {
		line := string(bs)
		if data, ok := strings.CutPrefix(line, "250-"); ok {
			lines = append(lines, data)
			return true, nil
		}
		status = line
		return false, nil
	})

	switch {
	case err != nil:
		return nil, err
	case status == "":
		return nil, errors.New("the connection closed before the end of the reply")
	case status != "250 OK":
		return nil, replyError(status)
	}
	return lines, nil
}

// quoteString returns a QuotedString of the protocol, in which a backslash escapes the next character.
func quoteString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
