// SPDX-License-Identifier: GPL-3.0-or-later

package nginx

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
)

// stubStatus has the values of the stub_status page, in the order of the page.
type stubStatus struct {
	active int64 // open client connections, including the waiting ones

	// Totals since NGINX started.
	accepts  int64 // accepted connections
	handled  int64 // less than accepts if NGINX reached a limit, such as worker_connections
	requests int64

	reading int64 // connections on which NGINX reads a request header
	writing int64 // connections on which NGINX writes a response
	waiting int64 // idle connections
}

// reStubStatus matches this page. Tengine adds a fourth total, request_time.
//
//	Active connections: 291
//	server accepts handled requests
//	 16630948 16630948 31070465
//	Reading: 6 Writing: 179 Waiting: 106
var reStubStatus = regexp.MustCompile(`^Active connections: (\d+)` +
	`\D+(\d+) (\d+) (\d+)(?: \d+)?` +
	`\s+Reading: (\d+) Writing: (\d+) Waiting: (\d+)`)

func parseStubStatus(r io.Reader) (*stubStatus, error) {
	page, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read stub status: %w", err)
	}

	match := reStubStatus.FindSubmatch(page)
	if match == nil {
		return nil, errors.New("no NGINX status in the response: check that 'url' is the stub_status page")
	}

	var s stubStatus
	values := []*int64{&s.active, &s.accepts, &s.handled, &s.requests, &s.reading, &s.writing, &s.waiting}
	for i, value := range values {
		*value, err = strconv.ParseInt(string(match[i+1]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("parse stub status: %w", err)
		}
	}

	return &s, nil
}
