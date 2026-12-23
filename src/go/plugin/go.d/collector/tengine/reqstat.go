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
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("read status page: %w", err)
	}
	if rows == 0 {
		return nil, publicError(errNoRequests)
	}

	return &totals, nil
}

func (t *reqstatTotals) addRow(row string) error {
	var i int
	for field := range strings.SplitSeq(row, ",") {
		if i == len(t) {
			return fmt.Errorf("expected %d counters, got more", len(t))
		}
		value, err := strconv.ParseInt(field, 10, 64)
		if err != nil {
			// The key (typically host and server address) precedes the first integer.
			if i == 0 {
				continue
			}
			return fmt.Errorf("invalid counter %s", reqstatCounters[i])
		}
		t[i] += value
		i++
	}
	if i != len(t) {
		return fmt.Errorf("expected %d counters, got %d", len(t), i)
	}
	return nil
}

// publicError keeps the message of an error visible for jobs that use secret references.
func publicError(err error) error { return dyncfg.NewPublicError(err.Error(), err) }
