// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// reqstatCounters names the counters of a row of the ngx_http_reqstat_module page, in the order of the page. A row
// starts with its key, which the Tengine configuration defines and which can contain commas:
//
//	a.example.org,127.0.0.1:8080,178,290,2,2,2,0,0,0,0,0,0,0,0,2,0,0,0,0,0,0,0,0,0,0,0,0,0,0,0
//
// https://github.com/alibaba/tengine/blob/3.2.1/docs/modules/ngx_http_reqstat_module.md
var reqstatCounters = [...]string{
	"bytes_in", "bytes_out", "conn_total", "req_total",
	"http_2xx", "http_3xx", "http_4xx", "http_5xx", "http_other_status",
	"rt", "ups_req", "ups_rt", "ups_tries", // rt and ups_rt are sums of milliseconds; no chart shows them
	"http_200", "http_206", "http_302", "http_304", "http_403", "http_404", "http_416", "http_499",
	"http_500", "http_502", "http_503", "http_504", "http_508", "http_other_detail_status",
	"http_ups_4xx", "http_ups_5xx",
}

// reqstatTotals has the sum of all rows for each of reqstatCounters.
type reqstatTotals [len(reqstatCounters)]int64

var (
	errNoRequests = errors.New("the status page is empty: Tengine has not counted any request yet")
	errNotReqstat = errors.New("the response is not a Tengine request status page in the default format")
)

func parseReqstat(r io.Reader) (*reqstatTotals, error) {
	var totals reqstatTotals
	var rows int

	sc := bufio.NewScanner(r)
	for sc.Scan() {
		rows++
		if err := totals.addRow(sc.Text()); err != nil {
			return nil, fmt.Errorf("%w: line %d: %w", publicError(errNotReqstat), rows, err)
		}
	}
	if err := sc.Err(); errors.Is(err, bufio.ErrTooLong) {
		return nil, fmt.Errorf("%w: line %d: %w", publicError(errNotReqstat), rows+1, err)
	} else if err != nil {
		return nil, fmt.Errorf("read status page: %w", err)
	}
	if rows == 0 {
		return nil, publicError(errNoRequests)
	}

	return &totals, nil
}

// addRow adds the counters of a row, which are its last fields. The fields before them are the key.
func (t *reqstatTotals) addRow(row string) error {
	fields := strings.Split(row, ",")
	keyLen := len(fields) - len(t)
	if keyLen < 1 {
		return fmt.Errorf("expected a key and %d counters, got %d fields", len(t), len(fields))
	}

	// Indicators of req_status_zone_add_indicator follow the default counters, so the field before the last 29 is then
	// a counter. A key that ends with a number after a comma looks the same and is rejected too.
	if keyLen > 1 && isInteger(fields[keyLen-1]) {
		return fmt.Errorf("more than %d counters", len(t))
	}

	for i, field := range fields[keyLen:] {
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			return fmt.Errorf("invalid counter %s", reqstatCounters[i])
		}
		t[i] += value
	}
	return nil
}

func isInteger(s string) bool {
	_, err := strconv.ParseInt(s, 10, 64)
	return err == nil
}

// publicError keeps the message of an error visible for jobs that use secret references.
func publicError(err error) error { return dyncfg.NewPublicError(err.Error(), err) }
