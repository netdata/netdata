// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import "context"

type loginCounts struct {
	sessions sessionCounts
	users    userCounts
}

// queryLogind counts the current sessions and users. It returns no counts if any of them cannot be read.
func (c *Collector) queryLogind(ctx context.Context) (loginCounts, error) {
	if err := ctx.Err(); err != nil {
		return loginCounts{}, err
	}
	conn, err := c.openConnection(ctx)
	if err != nil {
		return loginCounts{}, err
	}

	sessions, err := c.countSessions(ctx, conn)
	if err != nil {
		return loginCounts{}, err
	}
	users, err := c.countUsers(ctx, conn)
	if err != nil {
		return loginCounts{}, err
	}
	return loginCounts{sessions: sessions, users: users}, nil
}
