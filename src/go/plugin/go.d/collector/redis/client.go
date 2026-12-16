// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/redis/go-redis/v9"

	"github.com/netdata/netdata/go/plugins/pkg/tlscfg"
)

type redisClient interface {
	Info(ctx context.Context, section ...string) *redis.StringCmd
	Ping(ctx context.Context) *redis.StatusCmd
	SlowLogGet(ctx context.Context, num int64) *redis.SlowLogCmd
	Close() error
}

// client shares its connections between collection and the Functions of a job.
type client struct {
	*redis.Client // each request is limited by the timeout of the job

	slowLog *redis.Client // each request is limited only by its context, which must have a deadline
}

func (c *client) SlowLogGet(ctx context.Context, num int64) *redis.SlowLogCmd {
	return c.slowLog.SlowLogGet(ctx, num)
}

// noopLogger silences go-redis, which otherwise writes to stderr. The collector reports client errors itself.
type noopLogger struct{}

func (noopLogger) Printf(context.Context, string, ...any) {}

// newRedisClient returns a client for the configured address. It connects on the first command.
func (c *Collector) newRedisClient(ctx context.Context) (*client, error) {
	opts, err := redis.ParseURL(c.Address)
	if err != nil {
		// url.Error repeats the raw address, which may embed credentials.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("invalid 'address': %w", urlErr.Err)
		}
		return nil, err
	}

	tlsConfig, err := tlscfg.NewTLSConfig(ctx, c.TLSConfig)
	if err != nil {
		return nil, err
	}
	if tlsConfig != nil {
		// A rediss:// address sets the server name used for hostname verification.
		if opts.TLSConfig != nil {
			tlsConfig.ServerName = opts.TLSConfig.ServerName
		}
		opts.TLSConfig = tlsConfig
	}

	// Credentials in the address take precedence over the username and password options.
	if opts.Username == "" {
		opts.Username = c.Username
	}
	if opts.Password == "" {
		opts.Password = c.Password
	}

	// The second connection is opened only while the first is in use, so that a long Top Queries request does not delay
	// collection.
	opts.PoolSize = 2
	opts.MaxIdleConns = 1

	opts.DialTimeout = c.Timeout.Duration()
	opts.ReadTimeout = c.Timeout.Duration()
	opts.WriteTimeout = c.Timeout.Duration()

	// Without it, requests ignore the deadline of their context.
	opts.ContextTimeoutEnabled = true

	rdb := redis.NewClient(opts)
	return &client{
		Client:  rdb,
		slowLog: rdb.WithTimeout(0),
	}, nil
}

// currentClient returns the client to callers that run concurrently with Init and Cleanup.
func (c *Collector) currentClient() (redisClient, error) {
	c.rdbMu.RLock()
	defer c.rdbMu.RUnlock()

	if c.rdb == nil {
		return nil, errors.New("redis client is not ready")
	}
	return c.rdb, nil
}

func (c *Collector) setClient(rdb redisClient) {
	c.rdbMu.Lock()
	defer c.rdbMu.Unlock()

	c.rdb = rdb
}

func (c *Collector) closeClient() error {
	c.rdbMu.Lock()
	rdb := c.rdb
	c.rdb = nil
	c.rdbMu.Unlock()

	if rdb == nil {
		return nil
	}
	return rdb.Close()
}
