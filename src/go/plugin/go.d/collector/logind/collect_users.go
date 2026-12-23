// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"fmt"
)

type userCounts struct {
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
		state, err := conn.GetUserState(ctx, user)
		if isGone(err) {
			continue
		}
		if err != nil {
			return userCounts{}, fmt.Errorf("get user state: %w", err)
		}
		c.countUser(&counts, state)
	}
	return counts, nil
}

// countUser adds one user to the counts. The states are described in
// https://www.freedesktop.org/software/systemd/man/latest/sd_uid_get_state.html.
// The state "offline" is missing here, because logind does not list users in that state.
func (c *Collector) countUser(counts *userCounts, state string) {
	switch state {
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
