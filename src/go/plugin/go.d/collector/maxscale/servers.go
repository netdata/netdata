// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"net"
	"strconv"
	"strings"
	"time"
)

// serverStates has the name of the chart dimension for every state that a server can have, except "Auth Error" and
// "Need DNS lookup", which come together with "Down" or "Running". The states come from Target::status_to_string:
// https://github.com/mariadb-corporation/MaxScale/blob/maxscale-24.02.8/server/core/target.cc
var serverStates = map[string]string{
	"Master":       "master",
	"Slave":        "slave",
	"Running":      "running",
	"Down":         "down",
	"Maintenance":  "maintenance",
	"Draining":     "draining",
	"Drained":      "drained",
	"Relay Master": "relay_master",
	"Binlog Relay": "binlog_relay",
	"Synced":       "synced",
}

// address returns the host and port of the server, or the path of its Unix socket.
func (s *server) address() string {
	params := s.Attributes.Parameters
	if params.Socket != "" {
		return params.Socket
	}
	return net.JoinHostPort(params.Address, strconv.Itoa(params.Port))
}

// activeStates returns the dimensions of the states that the server has now.
func (s *server) activeStates() map[string]bool {
	active := make(map[string]bool)
	for state := range strings.SplitSeq(s.Attributes.State, ",") {
		if dimension, ok := serverStates[strings.TrimSpace(state)]; ok {
			active[dimension] = true
		}
	}
	return active
}

// selectChartedServers returns the servers that have charts. Servers with names such as db.one and db_one share a chart
// ID, so their values would add up in one chart. The server that already has the chart keeps it for as long as MaxScale
// reports it.
func (c *Collector) selectChartedServers(servers []server) map[string]server {
	charted := make(map[string]server, len(servers))
	for _, srv := range servers {
		key := serverChartKey(srv.Name)

		if other, ok := charted[key]; ok {
			if c.chartedServers[key].Name != srv.Name {
				srv, other = other, srv
			}
			c.Limit("maxscale:shared-chart-id", 1, time.Hour).
				Warningf("skipping server %q: its chart ID is taken by %q", other.Name, srv.Name)
		}

		charted[key] = srv
	}
	return charted
}

// chartIDReplacer changes a server name as the chart engine does when it builds a chart ID from it
// (chartengine/identity.go).
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

// serverChartKey returns the part of a chart ID that comes from the server name.
func serverChartKey(name string) string { return chartIDReplacer.Replace(name) }
