// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// A nil field is missing from this report. A present scoreboard can have zero connections in every state.
type serverStatus struct {
	totalAccesses  *int64
	totalKilobytes *int64
	busyServers    *int64
	idleServers    *int64
	uptime         *int64
	scoreboard     *scoreboard
}

// Scoreboard counts and metric fields share this order.
var scoreboardStates = [...]struct {
	symbol byte
	name   string
}{
	{'_', "waiting"},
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

type scoreboard [len(scoreboardStates)]float64

func parseScoreboard(value []byte) *scoreboard {
	var counts [256]int
	for _, symbol := range value {
		counts[symbol]++
	}
	var slots scoreboard
	for i, state := range scoreboardStates {
		slots[i] = float64(counts[state.symbol])
	}
	return &slots
}

func parseResponse(r io.Reader) (*serverStatus, error) {
	scanner := bufio.NewScanner(r)
	// A scoreboard can span the whole response. Allow the scanner one extra byte to detect EOF.
	scanner.Buffer(nil, web.DefaultResponseBodyLimit+1)

	var status serverStatus
	for scanner.Scan() {
		key, value, ok := bytes.Cut(scanner.Bytes(), []byte(":"))
		if !ok || bytes.IndexByte(value, ':') >= 0 {
			continue
		}
		if err := status.set(string(bytes.TrimSpace(key)), bytes.TrimSpace(value)); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read server status: %w", err)
	}
	if status == (serverStatus{}) {
		return nil, errors.New("no Lighttpd metrics in server status")
	}
	return &status, nil
}

func (s *serverStatus) set(key string, value []byte) error {
	var err error
	switch key {
	case "BusyWorkers", "IdleWorkers":
		return fmt.Errorf("found %s in Apache status page", key)
	case "Total Accesses":
		s.totalAccesses, err = parseInt(value)
	case "Total kBytes":
		s.totalKilobytes, err = parseInt(value)
	case "BusyServers":
		s.busyServers, err = parseInt(value)
	case "IdleServers":
		s.idleServers, err = parseInt(value)
	case "Uptime":
		s.uptime, err = parseInt(value)
	case "Scoreboard":
		s.scoreboard = parseScoreboard(value)
	}
	if err != nil {
		return fmt.Errorf("invalid integer for %s", key)
	}
	return nil
}

func parseInt(value []byte) (*int64, error) {
	v, err := strconv.ParseInt(string(value), 10, 64)
	return &v, err
}
