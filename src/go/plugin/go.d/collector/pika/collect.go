// SPDX-License-Identifier: GPL-3.0-or-later

package pika

import (
	"cmp"
	"context"
	"errors"
	"fmt"
)

func (c *Collector) collect(ctx context.Context) error {
	info, err := c.queryInfo(ctx)
	if err != nil {
		return err
	}
	c.metrics.observe(info)
	return nil
}

func (c *Collector) queryInfo(ctx context.Context) (*serverInfo, error) {
	reply, err := c.client.Info(ctx, "all").Result()
	// When the job stops during the command, return the cancellation.
	if err := cmp.Or(ctx.Err(), err); err != nil {
		return nil, fmt.Errorf("command 'INFO all': %w", err)
	}

	info := parseInfo(reply)
	if info.version == "" {
		return nil, errors.New("command 'INFO all': the reply has no pika_version, so the server is not Pika")
	}
	return info, nil
}
