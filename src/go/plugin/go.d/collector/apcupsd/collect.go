// SPDX-License-Identifier: GPL-3.0-or-later

package apcupsd

import (
	"context"
	"errors"
	"fmt"
)

func (c *Collector) collectStatus(ctx context.Context) (*apcupsdStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.conn == nil {
		conn := c.newConn(c.Config)
		if err := conn.connect(); err != nil {
			return nil, fmt.Errorf("connect to apcupsd: %w", err)
		}
		c.conn = conn
	}

	resp, err := c.conn.status()
	if err != nil {
		c.Cleanup(ctx)
		return nil, fmt.Errorf("request apcupsd status: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	st, err := parseStatus(resp)
	if err != nil {
		return nil, fmt.Errorf("parse apcupsd status: %w", err)
	}
	if st.status == "" {
		return nil, errors.New("unexpected response: status is empty")
	}
	return st, nil
}
