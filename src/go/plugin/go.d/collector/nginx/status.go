// SPDX-License-Identifier: GPL-3.0-or-later

package nginx

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

var reStatus = regexp.MustCompile(`^Active connections: ([0-9]+)\n[^\d]+([0-9]+) ([0-9]+) ([0-9]+) ?([0-9]+)?\nReading: ([0-9]+) Writing: ([0-9]+) Waiting: ([0-9]+)`)

type stubStatus struct {
	active, reading, writing, waiting int64
	accepts, handled, requests        int64
	requestTime                       *int64 // Tengine only, cumulative response time in milliseconds.
}

func parseStubStatus(r io.Reader) (*stubStatus, error) {
	sc := bufio.NewScanner(r)
	// Even a Tengine line with four 64-bit totals fits in 128 bytes. Allow longer lines as before.
	sc.Buffer(make([]byte, 128), bufio.MaxScanTokenSize)
	var body strings.Builder
	for sc.Scan() {
		body.Write(bytes.Trim(sc.Bytes(), "\r\n "))
		body.WriteByte('\n')
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read stub status: %w", err)
	}

	matches := reStatus.FindStringSubmatch(body.String())
	if matches == nil {
		return nil, errors.New("invalid stub status response")
	}

	// The optional request_time capture is empty for NGINX. The remaining fields keep their positions.
	fields := matches[1:]
	var values [8]int64
	for i, field := range fields {
		if field == "" {
			continue
		}
		v, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("stub status field %d is out of range", i+1)
		}
		values[i] = v
	}

	status := &stubStatus{
		active:   values[0],
		accepts:  values[1],
		handled:  values[2],
		requests: values[3],
		reading:  values[5],
		writing:  values[6],
		waiting:  values[7],
	}
	if fields[4] != "" {
		status.requestTime = new(values[4])
	}
	return status, nil
}
