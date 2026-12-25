// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"context"
	"errors"

	"github.com/redis/go-redis/v9"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

func (c *Collector) initRedisClient(ctx context.Context) (*redis.Client, error) {
	opts, err := redis.ParseURL(c.Address)
	if err != nil {
		// The parser error may contain credentials embedded in the URL.
		return nil, errors.New("invalid 'address' URL")
	}

	tlsConfig, err := tlscfg.NewTLSConfig(ctx, c.TLSConfig)
	if err != nil {
		return nil, err
	}

	if opts.TLSConfig != nil && tlsConfig != nil {
		tlsConfig.ServerName = opts.TLSConfig.ServerName
	}

	opts.PoolSize = 1
	opts.ContextTimeoutEnabled = true
	opts.TLSConfig = tlsConfig
	opts.DialTimeout = c.Timeout.Duration()
	opts.ReadTimeout = c.Timeout.Duration()
	opts.WriteTimeout = c.Timeout.Duration()

	return redis.NewClient(opts), nil
}
