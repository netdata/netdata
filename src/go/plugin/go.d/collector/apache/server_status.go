// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// serverStatus is a report of mod_status. A field is nil if the report does not have it, or its value is not valid.
type serverStatus struct {
	busyWorkers *int64
	idleWorkers *int64
	scoreboard  *scoreboard

	// With an asynchronous MPM, such as event.
	connections          *int64
	writingConnections   *int64
	keepAliveConnections *int64
	closingConnections   *int64

	// With ExtendedStatus On. The averages cover the time since Apache started and are multiplied by precision.
	totalAccesses     *int64
	totalKilobytes    *int64
	uptime            *int64 // seconds
	requestsPerSecond *int64
	bytesPerSecond    *int64
	bytesPerRequest   *int64
}

// scoreboard is the number of worker slots by the character that the report shows for their state.
type scoreboard [256]int64

// precision keeps five decimals of the averages. The charts divide by it.
const precision = 100_000

func parseServerStatus(r io.Reader) (*serverStatus, error) {
	scanner := bufio.NewScanner(r)
	// The scoreboard is one line with a character for every worker slot, so only the limit of the response size applies
	// to it. The scanner needs one byte more than the longest line.
	scanner.Buffer(nil, web.DefaultResponseBodyLimit+1)

	var status serverStatus
	for scanner.Scan() {
		field, value, ok := bytes.Cut(scanner.Bytes(), []byte(":"))
		if !ok {
			continue
		}
		if err := status.set(field, bytes.TrimSpace(value)); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read server status: %w", err)
	}

	return &status, nil
}

func (s *serverStatus) isEmpty() bool { return *s == serverStatus{} }

func (s *serverStatus) set(field, value []byte) error {
	switch string(field) {
	case "BusyWorkers":
		s.busyWorkers = parseInt(value)
	case "IdleWorkers":
		s.idleWorkers = parseInt(value)
	case "Scoreboard":
		s.scoreboard = parseScoreboard(value)
	case "ConnsTotal":
		s.connections = parseInt(value)
	case "ConnsAsyncWriting":
		s.writingConnections = parseInt(value)
	case "ConnsAsyncKeepAlive":
		s.keepAliveConnections = parseInt(value)
	case "ConnsAsyncClosing":
		s.closingConnections = parseInt(value)
	case "Total Accesses":
		s.totalAccesses = parseInt(value)
	case "Total kBytes":
		s.totalKilobytes = parseInt(value)
	case "Uptime":
		s.uptime = parseInt(value)
	case "ReqPerSec":
		s.requestsPerSecond = parseAverage(value)
	case "BytesPerSec":
		s.bytesPerSecond = parseAverage(value)
	case "BytesPerReq":
		s.bytesPerRequest = parseAverage(value)
	case "BusyServers", "IdleServers":
		return fmt.Errorf("found '%s': this is the status page of Lighttpd, not Apache", field)
	}
	return nil
}

func parseScoreboard(value []byte) *scoreboard {
	var slots scoreboard
	for _, symbol := range value {
		slots[symbol]++
	}
	return &slots
}

func parseInt(value []byte) *int64 {
	v, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

// parseAverage returns the value multiplied by precision. A value that a chart cannot show, such as NaN, is not valid.
func parseAverage(value []byte) *int64 {
	v, err := strconv.ParseFloat(string(value), 64)
	if err != nil {
		return nil
	}
	scaled := v * precision
	if math.IsNaN(scaled) || math.Abs(scaled) >= math.MaxInt64 {
		return nil
	}
	return new(int64(scaled))
}
