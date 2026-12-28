// SPDX-License-Identifier: GPL-3.0-or-later

package zookeeper

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// mntrClient sends the mntr command to ZooKeeper, which closes the connection after its reply.
// https://zookeeper.apache.org/doc/current/zookeeperAdmin.html#sc_4lw
type mntrClient struct {
	config socket.Config
}

func newMntrClient(ctx context.Context, cfg Config) (*mntrClient, error) {
	client := &mntrClient{
		config: socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		},
	}

	if cfg.UseTLS {
		tlsConfig, err := tlscfg.NewTLSConfig(ctx, cfg.TLSConfig)
		if err != nil {
			return nil, fmt.Errorf("TLS configuration: %w", err)
		}
		if tlsConfig == nil {
			// No other TLS option is set. Without a configuration, the connection would not use TLS.
			tlsConfig = &tls.Config{}
		}
		client.config.TLSConf = tlsConfig
	}

	return client, nil
}

// readStats has no limit for the number of lines: ZooKeeper 3.6 and later adds 10 lines for each top-level znode.
func (c *mntrClient) readStats() (*serverStats, error) {
	conn := socket.New(c.config)
	if err := conn.Connect(); err != nil {
		return nil, err
	}
	defer func() { _ = conn.Disconnect() }()

	stats := &serverStats{
		values: make(map[string]float64),
	}

	err := conn.Command("mntr", func(bs []byte) (bool, error) {
		line := string(bs)
		if stats.empty() && !strings.HasPrefix(line, statPrefix) {
			// Instead of the statistics, ZooKeeper sends a message such as
			// "mntr is not executed because it is not in the whitelist."
			return false, fmt.Errorf("unexpected reply: %q", line)
		}
		stats.addLine(line)
		return true, nil
	})
	if err != nil {
		return nil, err
	}
	if stats.empty() {
		return nil, errors.New("the reply has no statistics")
	}

	return stats, nil
}
