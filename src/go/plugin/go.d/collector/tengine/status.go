// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Numeric columns in the default ngx_http_reqstat_module format.
// https://tengine.taobao.org/document/http_reqstat.html
var reqstatFields = [...]string{
	"bytes_in", "bytes_out", "conn_total", "req_total",
	"http_2xx", "http_3xx", "http_4xx", "http_5xx", "http_other_status",
	"rt", "ups_req", "ups_rt", "ups_tries",
	"http_200", "http_206", "http_302", "http_304", "http_403", "http_404", "http_416", "http_499",
	"http_500", "http_502", "http_503", "http_504", "http_508", "http_other_detail_status",
	"http_ups_4xx", "http_ups_5xx",
}

type reqstatTotals [len(reqstatFields)]int64

func parseStatus(r io.Reader) (*reqstatTotals, error) {
	var totals reqstatTotals
	var rows int
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		rows++
		if err := totals.addRow(scanner.Text()); err != nil {
			return nil, fmt.Errorf("reqstat row %d: %w", rows, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read reqstat: %w", err)
	}
	if rows == 0 {
		return nil, errors.New("empty reqstat response")
	}
	return &totals, nil
}

func (totals *reqstatTotals) addRow(line string) error {
	var i int
	for field := range strings.SplitSeq(line, ",") {
		if i == len(totals) {
			return fmt.Errorf("expected %d counters, got more", len(totals))
		}
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			// The key (typically host and server address) precedes the first integer.
			if i == 0 {
				continue
			}
			return fmt.Errorf("invalid counter %s", reqstatFields[i])
		}
		totals[i] += value
		i++
	}
	if i != len(totals) {
		return fmt.Errorf("expected %d counters, got %d", len(totals), i)
	}
	return nil
}
