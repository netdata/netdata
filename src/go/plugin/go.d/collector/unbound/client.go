// SPDX-License-Identifier: GPL-3.0-or-later

package unbound

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

// Both commands return the same statistics. Unless Unbound has "statistics-cumulative: yes", commandStats also resets
// the counters.
const (
	commandStats        = "stats"
	commandStatsNoReset = "stats_noreset"
)

// controlClient sends commands to the remote control interface of Unbound, which closes the connection after its reply.
// https://unbound.docs.nlnetlabs.nl/en/latest/manpages/unbound-control.html
type controlClient struct {
	config socket.Config
}

func newControlClient(ctx context.Context, cfg Config) (*controlClient, error) {
	client := &controlClient{
		config: socket.Config{
			Address: cfg.Address,
			Timeout: cfg.Timeout.Duration(),
		},
	}

	// Unbound never uses TLS on a Unix socket.
	if cfg.UseTLS && !socket.IsUnixSocket(cfg.Address) {
		if cfg.TLSCert == "" || cfg.TLSKey == "" {
			return nil, errors.New("TLS needs both 'tls_cert' and 'tls_key'")
		}
		tlsConfig, err := tlscfg.NewTLSConfig(ctx, cfg.TLSConfig)
		if err != nil {
			return nil, fmt.Errorf("TLS configuration: %w", err)
		}
		client.config.TLSConf = tlsConfig
	}

	return client, nil
}

func (c *controlClient) readStats(command string) (*serverStats, error) {
	conn := socket.New(c.config)
	if err := conn.Connect(); err != nil {
		return nil, err
	}
	defer func() { _ = conn.Disconnect() }()

	stats := newServerStats()
	// UBCT1 is the version of the control protocol.
	err := conn.Command("UBCT1 "+command+"\n", func(line []byte) (bool, error) {
		return true, stats.addLine(string(line))
	})
	if err != nil {
		return nil, err
	}
	if len(stats.total) == 0 {
		return nil, errors.New("the reply has no statistics")
	}

	return stats, nil
}
