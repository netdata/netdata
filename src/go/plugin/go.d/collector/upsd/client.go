// SPDX-License-Identifier: GPL-3.0-or-later

package upsd

import (
	"encoding/csv"
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

const (
	commandUsername = "USERNAME %s"
	commandPassword = "PASSWORD %s"
	commandListUPS  = "LIST UPS"
	commandListVar  = "LIST VAR %s"
	commandLogout   = "LOGOUT"
)

// https://github.com/networkupstools/nut/blob/81fca30b2998fa73085ce4654f075605ff0b9e01/docs/net-protocol.txt#L647
var errUpsdCommand = errors.New("upsd command error")

type upsdConn interface {
	connect() error
	disconnect() error
	authenticate(string, string) error
	upsUnits() ([]upsUnit, error)
}

type upsUnit struct {
	name string
	vars map[string]string
}

func newUpsdConn(conf Config) upsdConn {
	return &upsdClient{
		conn: socket.New(socket.Config{
			Timeout: conf.Timeout.Duration(),
			Address: conf.Address,
		}),
	}
}

type upsdClient struct {
	conn socket.Client
}

func (c *upsdClient) connect() error {
	return c.conn.Connect()
}

func (c *upsdClient) disconnect() error {
	_, _ = c.sendCommand(commandLogout)
	return c.conn.Disconnect()
}

func (c *upsdClient) authenticate(username, password string) error {
	cmd := fmt.Sprintf(commandUsername, username)
	resp, err := c.sendCommand(cmd)
	if err != nil {
		return err
	}
	if resp[0] != "OK" {
		return errors.New("authentication failed: invalid username")
	}

	cmd = fmt.Sprintf(commandPassword, password)
	resp, err = c.sendCommand(cmd)
	if err != nil {
		return err
	}
	if resp[0] != "OK" {
		return errors.New("authentication failed: invalid password")
	}

	return nil
}

func (c *upsdClient) upsUnits() ([]upsUnit, error) {
	resp, err := c.sendCommand(commandListUPS)
	if err != nil {
		return nil, err
	}

	// sendCommand verified the BEGIN and END lines, so every line between them must name a UPS.
	var names []string
	for _, line := range resp[1 : len(resp)-1] {
		parts := splitLine(line)
		if len(parts) < 2 || parts[0] != "UPS" || parts[1] == "" {
			return nil, errors.New("invalid UPS entry in LIST UPS response")
		}
		names = append(names, parts[1])
	}

	var units []upsUnit
	for _, name := range names {
		lines, err := c.sendCommand(fmt.Sprintf(commandListVar, name))
		if err != nil {
			return nil, err
		}

		ups := upsUnit{
			name: name,
			vars: make(map[string]string),
		}
		for _, line := range lines {
			if !strings.HasPrefix(line, "VAR ") {
				continue
			}
			// VAR <ups> <variable> "<value>"
			if parts := splitLine(line); len(parts) >= 4 {
				ups.vars[parts[2]] = parts[3]
			}
		}
		units = append(units, ups)
	}

	return units, nil
}

func (c *upsdClient) sendCommand(cmd string) ([]string, error) {
	var resp []string
	var errMsg string
	endLine := getEndLine(cmd)

	err := c.conn.Command(cmd+"\n", func(bytes []byte) (bool, error) {
		line := string(bytes)
		resp = append(resp, line)

		if after, ok := strings.CutPrefix(line, "ERR "); ok {
			errMsg = after
		}

		return line != endLine && errMsg == "", nil
	})
	if err != nil {
		return nil, err
	}
	if errMsg != "" {
		return nil, fmt.Errorf("%w: %s (cmd: '%s')", errUpsdCommand, errMsg, redactCommand(cmd))
	}
	// Not errUpsdCommand: an empty response means the peer closed the
	// connection, so the caller must drop it, not keep using it.
	if len(resp) == 0 {
		return nil, fmt.Errorf("no response to command '%s'", redactCommand(cmd))
	}

	// The socket reader also returns nil on EOF. A partial list cannot establish device removal.
	if strings.HasPrefix(cmd, "LIST ") && (resp[0] != "BEGIN "+cmd || resp[len(resp)-1] != endLine) {
		return nil, fmt.Errorf("incomplete response to command '%s'", cmd)
	}
	return resp, nil
}

func getEndLine(cmd string) string {
	px, _, _ := strings.Cut(cmd, " ")

	switch px {
	case "USERNAME", "PASSWORD", "VER":
		return "OK"
	}
	return fmt.Sprintf("END %s", cmd)
}

// redactCommand returns cmd safe to put in an error or a log line. USERNAME
// and PASSWORD carry credentials in their arguments, so only the verb is kept.
// Every other command is logged in full: its arguments (the UPS name in
// "LIST VAR <ups>") are what makes the error diagnosable.
func redactCommand(cmd string) string {
	verb, _, _ := strings.Cut(cmd, " ")

	switch verb {
	case "USERNAME", "PASSWORD":
		return verb
	}
	return cmd
}

func splitLine(s string) []string {
	r := csv.NewReader(strings.NewReader(s))
	r.Comma = ' '

	parts, _ := r.Read()

	return parts
}
