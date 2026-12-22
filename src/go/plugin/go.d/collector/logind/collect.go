// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"fmt"
)

type loginCounts struct {
	sessionsRemote, sessionsLocal                                        float64
	sessionsConsole, sessionsGraphical, sessionsOther                    float64
	sessionsOnline, sessionsClosing, sessionsActive                      float64
	usersOffline, usersClosing, usersOnline, usersLingering, usersActive float64
}

func (c *Collector) collect(ctx context.Context) (loginCounts, error) {
	var counts loginCounts
	if err := ctx.Err(); err != nil {
		return counts, err
	}
	if c.conn == nil {
		conn, err := c.newLogindConn(c.Config)
		if err != nil {
			return counts, fmt.Errorf("connect to logind: %w", err)
		}
		c.conn = conn
	}

	if err := c.collectSessions(ctx, &counts); err != nil {
		return counts, err
	}
	if err := c.collectUsers(ctx, &counts); err != nil {
		return counts, err
	}
	return counts, ctx.Err()
}

func (c *Collector) collectSessions(ctx context.Context, counts *loginCounts) error {
	sessions, err := c.conn.ListSessions(ctx)
	if err != nil {
		return fmt.Errorf("list sessions: %w", err)
	}

	for _, session := range sessions {
		props, err := c.conn.GetSessionProperties(ctx, session.Path)
		if err != nil {
			return fmt.Errorf("get session properties: %w", err)
		}

		if remote, _ := props["Remote"].Value().(bool); remote {
			counts.sessionsRemote++
		} else {
			counts.sessionsLocal++
		}

		if v, ok := props["Type"]; ok {
			switch typ := v.Value(); typ {
			case "x11", "mir", "wayland":
				counts.sessionsGraphical++
			case "tty":
				counts.sessionsConsole++
			case "unspecified":
				counts.sessionsOther++
			default:
				c.Debugf("unknown session type %q", typ)
				counts.sessionsOther++
			}
		}

		switch state := props["State"].Value(); state {
		case "online":
			counts.sessionsOnline++
		case "active":
			counts.sessionsActive++
		case "closing":
			counts.sessionsClosing++
		case nil:
			// A session without a state still contributes to the other counts.
		default:
			c.Debugf("unknown session state %q", state)
		}
	}
	return nil
}

func (c *Collector) collectUsers(ctx context.Context, counts *loginCounts) error {
	users, err := c.conn.ListUsers(ctx)
	if err != nil {
		return fmt.Errorf("list users: %w", err)
	}

	for _, user := range users {
		v, err := c.conn.GetUserProperty(ctx, user.Path, "State")
		if err != nil {
			return fmt.Errorf("get user state: %w", err)
		}

		switch state := v.Value(); state {
		case "offline":
			counts.usersOffline++
		case "lingering":
			counts.usersLingering++
		case "online":
			counts.usersOnline++
		case "active":
			counts.usersActive++
		case "closing":
			counts.usersClosing++
		default:
			c.Debugf("unknown user state %q", state)
		}
	}
	return nil
}
