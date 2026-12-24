// SPDX-License-Identifier: GPL-3.0-or-later

package openvpn_status_log

import (
	"context"
	"strings"
	"time"
	"unicode"
)

func (c *Collector) collect(ctx context.Context) error {
	clients, err := parse(ctx, c.LogPath)
	if err != nil {
		return err
	}

	var active, in, out int64
	for _, client := range clients {
		in += client.bytesReceived
		out += client.bytesSent
		if client.commonName != "" && client.commonName != "UNDEF" {
			active++
		}
	}
	c.metrics.clients.Observe(float64(active))
	c.metrics.bytesIn.ObserveTotal(float64(in))
	c.metrics.bytesOut.ObserveTotal(float64(out))

	if c.perUserMatcher != nil && active > 0 {
		c.collectUsers(clients)
	}
	return ctx.Err()
}

func (c *Collector) collectUsers(clients []clientInfo) {
	// The last row for a common name supplies all its samples, even if its time is missing.
	now := time.Now().Unix()
	seen := make(map[string]bool)
	for i := len(clients) - 1; i >= 0; i-- {
		user := clients[i]
		name := user.commonName
		if seen[name] || !c.perUserMatcher.MatchString(name) {
			continue
		}
		seen[name] = true
		if strings.IndexFunc(name, unicode.IsSpace) >= 0 {
			c.Limit("invalid-common-name", 1, time.Hour).
				Warning("skipping per-user charts for common names containing whitespace")
			continue
		}
		c.observeUser(user, now)
	}
}
