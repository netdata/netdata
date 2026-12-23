// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"bufio"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// chartedCounters are the Squid counters that the charts show, by their names in the counters report. They grow from the
// start of Squid.
var chartedCounters = []string{
	"client_http.requests",
	"client_http.hits",
	"client_http.errors",
	"client_http.kbytes_in",
	"client_http.kbytes_out",
	"client_http.hit_kbytes_out",
	"server.all.requests",
	"server.all.errors",
	"server.all.kbytes_in",
	"server.all.kbytes_out",
}

// counterValues are the values of charted counters by name.
type counterValues map[string]metrix.SampleValue

// parseCounters returns the charted counters in a counters report. Each line of the report is a "name = value" pair.
func (c *Collector) parseCounters(report io.Reader) (counterValues, error) {
	counters := make(counterValues, len(chartedCounters))

	sc := bufio.NewScanner(report)
	for sc.Scan() {
		name, text, _ := strings.Cut(sc.Text(), "=")
		name = strings.TrimSpace(name)
		if !slices.Contains(chartedCounters, name) {
			continue
		}
		value, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			c.Debugf("skipping counter %s: %v", name, err)
			continue
		}
		counters[name] = metrix.SampleValue(value)
	}

	err := sc.Err()
	if errors.Is(err, bufio.ErrTooLong) {
		// The lines of the report are short, so this is a page of another server.
		return nil, nil
	}
	return counters, err
}
