// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// statsClient is one connection to Memcached. It must not be used after a failed query: a part of the reply can still
// be unread.
type statsClient struct {
	sock socket.Client
}

func newStatsClient(cfg Config) *statsClient {
	return &statsClient{
		sock: socket.New(socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		}),
	}
}

func (c *statsClient) connect() error {
	if err := c.sock.Connect(); err != nil {
		return fmt.Errorf("connect to Memcached: %w", err)
	}
	return nil
}

func (c *statsClient) disconnect() {
	_ = c.sock.Disconnect()
}

// queryStats runs the stats command. Its reply has a line "STAT <name> <value>" for each statistic, and ends with "END".
// https://github.com/memcached/memcached/blob/1.6.47/doc/protocol.txt#L1288
func (c *statsClient) queryStats() (serverStats, error) {
	stats := make(serverStats, len(usedStats))
	var complete bool

	err := c.sock.Command("stats\r\n", func(line []byte) (bool, error) {
		if string(line) == "END" {
			complete = true
			return false, nil
		}

		stat, ok := bytes.CutPrefix(line, []byte("STAT "))
		if !ok {
			// An error of Memcached, such as "CLIENT_ERROR unauthenticated", or the reply of another server.
			return false, fmt.Errorf("unexpected reply: %q", line)
		}
		name, value, _ := bytes.Cut(stat, []byte(" "))
		stats.set(name, value)

		return true, nil
	})

	switch {
	case err != nil:
		return nil, fmt.Errorf("command 'stats': %w", err)
	case !complete:
		return nil, errors.New("command 'stats': connection closed before the end of the reply")
	case len(stats) == 0:
		return nil, errors.New("command 'stats': the reply has none of the statistics that Netdata collects")
	}
	return stats, nil
}
