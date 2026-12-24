// SPDX-License-Identifier: GPL-3.0-or-later

package tor

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// A missing key in a partial reply must stay distinct from a measured zero.
type serverInfo struct {
	readBytes    *int64
	writtenBytes *int64
	uptime       *int64
}

func (c *Collector) queryServerInfo(ctx context.Context) (serverInfo, error) {
	if err := ctx.Err(); err != nil {
		return serverInfo{}, err
	}
	if c.conn == nil {
		conn := newControlConn(c.Config)
		if err := conn.connect(); err != nil {
			return serverInfo{}, fmt.Errorf("connect to Tor control port: %w", err)
		}
		c.conn = conn
	}

	info, err := c.conn.getInfo()
	if err != nil {
		c.Cleanup(ctx)
		return serverInfo{}, fmt.Errorf("GETINFO: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return serverInfo{}, err
	}
	if info == (serverInfo{}) {
		return serverInfo{}, errors.New("GETINFO: no metrics collected")
	}
	return info, nil
}

func (info *serverInfo) parseLine(line string) error {
	key, value, ok := strings.Cut(line, "=")
	if !ok {
		return errors.New("expected a key=value reply")
	}
	v, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return fmt.Errorf("invalid integer for %s", key)
	}
	switch key {
	case "traffic/read":
		info.readBytes = &v
	case "traffic/written":
		info.writtenBytes = &v
	case "uptime":
		info.uptime = &v
	}
	return nil
}
