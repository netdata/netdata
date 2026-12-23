// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// gearmanConn is one connection to gearmand. A failed query can leave its reply unread, so the connection must not be
// used for another query after one.
type gearmanConn interface {
	connect() error
	disconnect()
	queryStatus() ([]functionStatus, error)
	queryPriorityStatus() ([]functionPriorityStatus, error)
}

const (
	cmdStatus         = "status"
	cmdPriorityStatus = "prioritystatus"
)

// maxReplyLines limits a reply, which has a line for each function.
const maxReplyLines = 10000

func newGearmanConn(cfg Config) gearmanConn {
	return &gearmanClient{
		sock: socket.New(socket.Config{
			Address:      cfg.Address,
			Timeout:      cfg.Timeout.Duration(),
			MaxReadLines: maxReplyLines,
		}),
	}
}

// gearmanClient sends commands of the gearmand administrative protocol.
// https://github.com/gearman/gearmand/blob/6b960b01501c029b24a1abae2795ad1fad444f53/PROTOCOL#L527
type gearmanClient struct {
	sock socket.Client
}

func (c *gearmanClient) connect() error {
	return c.sock.Connect()
}

func (c *gearmanClient) disconnect() {
	_ = c.sock.Disconnect()
}

func (c *gearmanClient) queryStatus() ([]functionStatus, error) {
	var functions []functionStatus

	err := c.query(cmdStatus, func(row string) error {
		fn, err := parseStatusRow(row)
		if err == nil && fn != nil {
			functions = append(functions, *fn)
		}
		return err
	})

	return functions, err
}

func (c *gearmanClient) queryPriorityStatus() ([]functionPriorityStatus, error) {
	var functions []functionPriorityStatus

	err := c.query(cmdPriorityStatus, func(row string) error {
		fn, err := parsePriorityStatusRow(row)
		if err == nil && fn != nil {
			functions = append(functions, *fn)
		}
		return err
	})

	return functions, err
}

// query sends a command and calls processRow for each line of the reply. The reply ends with a line that holds a dot.
func (c *gearmanClient) query(cmd string, processRow func(row string) error) error {
	var complete bool

	err := c.sock.Command(cmd+"\n", func(line []byte) (bool, error) {
		row := string(line)

		if row == "." {
			complete = true
			return false, nil
		}
		if isErrorReply(row) {
			return false, errors.New(row)
		}

		return true, processRow(row)
	})
	if err != nil {
		return fmt.Errorf("command '%s': %w", cmd, err)
	}
	if !complete {
		return fmt.Errorf("command '%s': connection closed before the end of the reply", cmd)
	}

	return nil
}

// isErrorReply reports whether a line is an error, such as "ERR UNKNOWN_COMMAND Unknown+server+command". The name of a
// function can start with ERR too, but its row has columns.
func isErrorReply(line string) bool {
	return strings.HasPrefix(line, "ERR ") && !strings.Contains(line, columnSeparator)
}
