// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"fmt"
)

type userCounts struct {
	offline   int
	lingering int
	online    int
	active    int
	closing   int
}

func (c *Collector) countUsers(ctx context.Context, conn logindConn) (userCounts, error) {
	users, err := conn.ListUsers(ctx)
	if err != nil {
		return userCounts{}, fmt.Errorf("list users: %w", err)
	}

	var counts userCounts
	for _, user := range users {
		state, err := conn.GetUserProperty(ctx, user.Path, "State")
		if isGone(err) {
			continue
		}
		if err != nil {
			return userCounts{}, fmt.Errorf("get user state: %w", err)
		}
		c.countUser(&counts, state.Value())
	}
	return counts, nil
}

// countUser adds one user to the counts. The states are described in
// https://www.freedesktop.org/software/systemd/man/latest/sd_uid_get_state.html.
func (c *Collector) countUser(counts *userCounts, state any) {
	switch state {
	case "offline":
		counts.offline++
	case "lingering":
		counts.lingering++
	case "online":
		counts.online++
	case "active":
		counts.active++
	case "closing":
		counts.closing++
	default: // "opening": logind is still setting up the user
		c.Debugf("user state %q is not charted", state)
	}
}
