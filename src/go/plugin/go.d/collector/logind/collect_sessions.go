// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux

package logind

import (
	"context"
	"fmt"

	"github.com/godbus/dbus/v5"
)

type sessionCounts struct {
	remote int
	local  int

	console   int
	graphical int
	other     int

	online  int
	active  int
	closing int
}

func (c *Collector) countSessions(ctx context.Context, conn logindConn) (sessionCounts, error) {
	sessions, err := conn.ListSessions(ctx)
	if err != nil {
		return sessionCounts{}, fmt.Errorf("list sessions: %w", err)
	}

	var counts sessionCounts
	for _, session := range sessions {
		props, err := conn.GetSessionProperties(ctx, session.Path)
		if isGone(err) {
			continue
		}
		if err != nil {
			return sessionCounts{}, fmt.Errorf("get session properties: %w", err)
		}
		c.countSession(&counts, props)
	}
	return counts, nil
}

// countSession adds one session to the counts. The properties and their values are described in
// https://www.freedesktop.org/software/systemd/man/latest/org.freedesktop.login1.html#Session%20Objects.
func (c *Collector) countSession(counts *sessionCounts, props map[string]dbus.Variant) {
	if remote, _ := props["Remote"].Value().(bool); remote {
		counts.remote++
	} else {
		counts.local++
	}

	switch props["Type"].Value() {
	case "tty":
		counts.console++
	case "x11", "wayland", "mir":
		counts.graphical++
	default: // "unspecified" and "web"
		counts.other++
	}

	switch state := props["State"].Value(); state {
	case "online":
		counts.online++
	case "active":
		counts.active++
	case "closing":
		counts.closing++
	default: // "opening": logind is still setting up the session
		c.Debugf("session state %q is not charted", state)
	}
}
