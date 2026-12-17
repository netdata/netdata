// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) scrapeStatus(ctx context.Context) (*serverStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, err
	}

	var status *serverStatus
	if err := web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) error {
		var err error
		status, err = parseResponse(body)
		return err
	}); err != nil {
		return nil, err
	}
	if *status == (serverStatus{}) {
		return nil, fmt.Errorf("nothing was collected from %s", c.RedactedURL())
	}
	if c.charts == nil {
		c.charts = newChartSelection(status)
	}
	return status, nil
}

func parseResponse(r io.Reader) (*serverStatus, error) {
	s := bufio.NewScanner(r)
	// The scoreboard is a single line with one byte per worker slot. Allow
	// the whole HTTP body plus room for the scanner to observe EOF.
	s.Buffer(nil, web.DefaultResponseBodyLimit+1)
	var status serverStatus

	for s.Scan() {
		key, value, ok := bytes.Cut(s.Bytes(), []byte(":"))
		if !ok || bytes.IndexByte(value, ':') >= 0 {
			continue
		}
		value = bytes.TrimSpace(value)
		key = bytes.TrimSpace(key)
		switch string(key) {
		case "BusyServers", "IdleServers":
			return nil, fmt.Errorf("found '%s', Lighttpd data", key)
		case "BusyWorkers":
			status.BusyWorkers = parseInt(value)
		case "IdleWorkers":
			status.IdleWorkers = parseInt(value)
		case "ConnsTotal":
			status.ConnsTotal = parseInt(value)
		case "ConnsAsyncWriting":
			status.ConnsAsyncWriting = parseInt(value)
		case "ConnsAsyncKeepAlive":
			status.ConnsAsyncKeepAlive = parseInt(value)
		case "ConnsAsyncClosing":
			status.ConnsAsyncClosing = parseInt(value)
		case "Total Accesses":
			status.TotalAccesses = parseInt(value)
		case "Total kBytes":
			status.TotalKBytes = parseInt(value)
		case "Uptime":
			status.Uptime = parseInt(value)
		case "ReqPerSec":
			status.ReqPerSec = parseAverage(value)
		case "BytesPerSec":
			status.BytesPerSec = parseAverage(value)
		case "BytesPerReq":
			status.BytesPerReq = parseAverage(value)
		case "Scoreboard":
			status.Scoreboard = parseScoreboard(value)
		}
	}

	if err := s.Err(); err != nil {
		return nil, fmt.Errorf("read server status: %w", err)
	}
	return &status, nil
}

func parseScoreboard(line []byte) *scoreboard {
	var counts [256]int
	for _, symbol := range line {
		counts[symbol]++
	}
	var result scoreboard
	for i, state := range scoreboardStates {
		result[i] = float64(counts[state.symbol])
	}
	return &result
}

func parseInt(value []byte) *int64 {
	v, err := strconv.ParseInt(string(value), 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

// Keep the five decimal places used by the integer dimensions in charts.yaml.
func parseAverage(value []byte) *int64 {
	v, err := strconv.ParseFloat(string(value), 64)
	scaled := v * 100000
	if err != nil || math.IsNaN(scaled) || scaled >= 1<<63 || scaled < -1<<63 {
		return nil
	}
	return new(int64(scaled))
}
