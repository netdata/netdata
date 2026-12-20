// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"

	"gopkg.in/yaml.v2"
)

// beanstalkConn is one connection to beanstalkd. A failed query can leave its reply unread, so the connection
// must not be used for another query after one.
type beanstalkConn interface {
	connect() error
	disconnect() error
	queryStats() (*serverStats, error)
	queryListTubes() ([]string, error)
	// queryStatsTube returns nil stats when the tube does not exist.
	queryStatsTube(name string) (*tubeStats, error)
}

const (
	cmdQuit      = "quit"
	cmdStats     = "stats"
	cmdListTubes = "list-tubes"
	cmdStatsTube = "stats-tube"
)

// quitTimeout limits writing quit and waiting for the server to close the connection, each, so that stopping the job
// does not wait for the configured timeout.
const quitTimeout = 500 * time.Millisecond

// newBeanstalkConn reads replies without a line limit: the list-tubes reply has a line for each tube. A reply ends at
// the byte count it declares, and the timeout bounds how long it can take.
func newBeanstalkConn(cfg Config, log *logger.Logger) beanstalkConn {
	return &beanstalkClient{
		Logger: log,
		sock: socket.New(socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		}),
	}
}

// beanstalkClient sends commands of the beanstalkd protocol.
// https://github.com/beanstalkd/beanstalkd/blob/91c54fc05dc759ef27459ce4383934e1a4f2fb4b/doc/protocol.txt
type beanstalkClient struct {
	*logger.Logger

	sock socket.Client
}

func (c *beanstalkClient) connect() error {
	return c.sock.Connect()
}

// disconnect asks the server to close the connection, then closes the socket even if quit fails.
func (c *beanstalkClient) disconnect() error {
	// The socket applies its timeout to writing and to reading, separately. No later command uses this one.
	if sock, ok := c.sock.(*socket.Socket); ok {
		sock.Timeout = quitTimeout
	}
	_, _, _ = c.query(cmdQuit)
	return c.sock.Disconnect()
}

func (c *beanstalkClient) queryStats() (*serverStats, error) {
	data, err := c.queryData(cmdStats)
	if err != nil {
		return nil, err
	}

	stats, err := parseServerStats(data)
	if err != nil {
		return nil, fmt.Errorf("command '%s': %w", cmdStats, err)
	}

	return stats, nil
}

func (c *beanstalkClient) queryListTubes() ([]string, error) {
	data, err := c.queryData(cmdListTubes)
	if err != nil {
		return nil, err
	}

	var names []string
	if err := yaml.Unmarshal(data, &names); err != nil {
		return nil, fmt.Errorf("command '%s': %w", cmdListTubes, err)
	}

	return names, nil
}

func (c *beanstalkClient) queryStatsTube(name string) (*tubeStats, error) {
	cmd := cmdStatsTube + " " + name

	resp, data, err := c.query(cmd)
	if err != nil {
		return nil, err
	}
	switch resp {
	case "OK":
	case "NOT_FOUND":
		return nil, nil
	default:
		return nil, unexpectedResponse(cmd, resp)
	}

	stats, err := parseTubeStats(data)
	if err != nil {
		return nil, fmt.Errorf("command '%s': %w", cmd, err)
	}

	return stats, nil
}

// queryData sends a command and returns the data of its OK reply.
func (c *beanstalkClient) queryData(cmd string) ([]byte, error) {
	resp, data, err := c.query(cmd)
	if err != nil {
		return nil, err
	}
	if resp != "OK" {
		return nil, unexpectedResponse(cmd, resp)
	}
	return data, nil
}

// query sends a command and returns the first word of the reply and, for OK, the data that follows.
func (c *beanstalkClient) query(cmd string) (string, []byte, error) {
	c.Debugf("executing command: %s", cmd)

	var (
		resp   string
		data   []byte
		length int
	)

	err := c.sock.Command(cmd+"\r\n", func(line []byte) (bool, error) {
		if resp == "" {
			c.Debugf("command '%s' response: '%s'", cmd, line)

			var err error
			resp, length, err = parseResponseLine(string(line))
			if err != nil {
				return false, fmt.Errorf("response line '%s': %w", line, err)
			}

			return resp == "OK", nil
		}

		data = append(data, line...)
		data = append(data, '\n')

		return len(data) < length, nil
	})
	if err != nil {
		return "", nil, fmt.Errorf("command '%s': %w", cmd, err)
	}

	return resp, data, nil
}

// parseResponseLine returns the first word of a reply and, for "OK <bytes>", the length of the data.
func parseResponseLine(line string) (string, int, error) {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return "", 0, errors.New("empty response")
	}

	resp := parts[0]
	if resp != "OK" {
		return resp, 0, nil
	}

	if len(parts) < 2 {
		return "", 0, errors.New("missing bytes count")
	}

	length, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", 0, errors.New("invalid bytes count")
	}

	return resp, length, nil
}

func unexpectedResponse(cmd, resp string) error {
	return fmt.Errorf("command '%s': unexpected response '%s'", cmd, resp)
}
