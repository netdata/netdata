// SPDX-License-Identifier: GPL-3.0-or-later

package hddtemp

import "github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"

type daemonClient interface {
	readResponse() (string, error)
}

func newDaemonClient(cfg Config) daemonClient {
	return &socketClient{
		config: socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		},
	}
}

type socketClient struct {
	config socket.Config
}

// readResponse connects to the daemon, which sends one line without waiting for a request and closes the connection.
func (c *socketClient) readResponse() (string, error) {
	var response string
	err := socket.ConnectAndRead(c.config, func(line []byte) (bool, error) {
		response = string(line)
		return false, nil
	})
	return response, err
}
