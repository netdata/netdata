// SPDX-License-Identifier: GPL-3.0-or-later

package memcached

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

func newMemcachedConn(conf Config) socket.Client {
	return socket.New(socket.Config{
		Address: conf.Address,
		Timeout: conf.Timeout.Duration(),
	})
}

// https://github.com/memcached/memcached/blob/b1aefcdf8a265f8a5126e8aa107a50988fa1ec35/doc/protocol.txt#L1267
func (c *Collector) queryStats(ctx context.Context, onStat func(key, value []byte)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config)
		if err := conn.Connect(); err != nil {
			return fmt.Errorf("connect to Memcached: %w", err)
		}
		c.conn = conn
	}

	var complete, failed bool
	err := c.conn.Command("stats\r\n", func(line []byte) (bool, error) {
		line = bytes.TrimSpace(line)
		switch {
		case bytes.Equal(line, []byte("END")):
			complete = true
			return false, nil
		case bytes.HasPrefix(line, []byte("ERROR")):
			failed = true
			return false, nil
		}
		stat, ok := bytes.CutPrefix(line, []byte("STAT "))
		if !ok {
			return true, nil
		}
		if key, value, ok := bytes.Cut(stat, []byte(" ")); ok {
			onStat(key, value)
		}
		return true, nil
	})
	if err != nil {
		c.Cleanup(ctx)
		return fmt.Errorf("query Memcached stats: %w", err)
	}
	if failed {
		return errors.New("Memcached returned ERROR for stats")
	}
	if !complete {
		c.Cleanup(ctx)
		return errors.New("incomplete Memcached stats response")
	}
	return ctx.Err()
}
