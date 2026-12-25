// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// serverStatus is a report of mod_status. A field is nil if the report does not have it: Lighttpd has reported the idle
// servers and the scoreboard since 1.4.19.
type serverStatus struct {
	totalAccesses  *int64
	totalKilobytes *int64
	uptime         *int64 // seconds
	busyServers    *int64
	idleServers    *int64
	scoreboard     *scoreboard
}

// scoreboard is the number of connections in each of scoreboardStates, in the same order.
type scoreboard [len(scoreboardStates)]int64

// scoreboardStates are the states that a connection can have in the scoreboard, and the characters that stand for them.
var scoreboardStates = [...]struct {
	symbol byte
	name   string
}{
	{'_', "waiting"}, // a free slot, not a connection
	{'.', "open"},
	{'C', "close"},
	{'E', "hard_error"},
	{'k', "keepalive"},
	{'r', "read"},
	{'R', "read_post"},
	{'W', "write"},
	{'h', "handle_request"},
	{'q', "request_start"},
	{'Q', "request_end"},
	{'s', "response_start"},
	{'S', "response_end"},
}

func parseServerStatus(r io.Reader) (*serverStatus, error) {
	scanner := bufio.NewScanner(r)
	// The scoreboard is one line with a character for every connection slot, and there can be 65,535 slots. That is more
	// than a scanner reads by default, so only the limit of the response size applies. The scanner needs one byte more
	// than the longest line.
	scanner.Buffer(nil, web.DefaultResponseBodyLimit+1)

	var status serverStatus
	for scanner.Scan() {
		field, value, ok := bytes.Cut(scanner.Bytes(), []byte(":"))
		if !ok {
			continue
		}
		if err := status.set(string(field), bytes.TrimSpace(value)); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read server status: %w", err)
	}

	return &status, nil
}

func (s *serverStatus) isEmpty() bool { return *s == serverStatus{} }

func (s *serverStatus) set(field string, value []byte) (err error) {
	switch field {
	case "Total Accesses":
		s.totalAccesses, err = parseInt(value)
	case "Total kBytes":
		s.totalKilobytes, err = parseInt(value)
	case "Uptime":
		s.uptime, err = parseInt(value)
	case "BusyServers":
		s.busyServers, err = parseInt(value)
	case "IdleServers":
		s.idleServers, err = parseInt(value)
	case "Scoreboard":
		s.scoreboard = parseScoreboard(value)
	case "BusyWorkers", "IdleWorkers":
		return fmt.Errorf("found '%s': this is the status page of Apache, not Lighttpd", field)
	}
	if err != nil {
		return fmt.Errorf("the value of '%s' is not a number", field)
	}
	return nil
}

func parseInt(value []byte) (*int64, error) {
	v, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func parseScoreboard(value []byte) *scoreboard {
	var connections scoreboard
	for i, state := range scoreboardStates {
		connections[i] = int64(bytes.Count(value, []byte{state.symbol}))
	}
	return &connections
}
