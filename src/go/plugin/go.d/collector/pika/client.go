// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"context"
	"errors"
	"strings"

	"github.com/redis/go-redis/v9"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

// The error does not repeat the reason of the parser, which can quote a part of the password.
var errInvalidAddress = errors.New(
	"invalid address: want redis://host:port, with the special characters of the password percent-encoded",
)

// newClient returns a client that connects on the first command and keeps one connection. Pika uses the protocol of
// Redis.
func newClient(ctx context.Context, cfg Config) (*redis.Client, error) {
	opts, err := redis.ParseURL(cfg.Address)
	// A "#" in the password starts a URL fragment. A part of the password can then become the port.
	if err != nil || strings.Contains(cfg.Address, "#") {
		return nil, errInvalidAddress
	}

	tlsConfig, err := tlscfg.NewTLSConfig(ctx, cfg.TLSConfig)
	if err != nil {
		return nil, err
	}
	if tlsConfig != nil {
		// A rediss:// address sets the server name for the certificate verification.
		if opts.TLSConfig != nil {
			tlsConfig.ServerName = opts.TLSConfig.ServerName
		}
		opts.TLSConfig = tlsConfig
	}

	opts.PoolSize = 1
	opts.DialTimeout = cfg.Timeout.Duration()
	opts.ReadTimeout = cfg.Timeout.Duration()
	opts.WriteTimeout = cfg.Timeout.Duration()
	// Without it, commands ignore the deadline of their context.
	opts.ContextTimeoutEnabled = true

	return redis.NewClient(opts), nil
}
