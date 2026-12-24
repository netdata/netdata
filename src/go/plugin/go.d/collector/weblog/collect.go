// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func (c *Collector) collect(ctx context.Context) error {
	n, err := c.readLines(ctx)
	if err != nil {
		if n == 0 {
			return fmt.Errorf("read log: %w", err)
		}
		// The reader does not return these lines again, so publish them.
		c.Limit("weblog:partial-read", 1, time.Hour).Warningf("read log after %d lines: %v", n, err)
	}
	c.metrics.write()
	return nil
}

// readLines counts the lines written to the log since the last poll. It returns the number of lines.
func (c *Collector) readLines(ctx context.Context) (int, error) {
	loggedUnmatched := false
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return n, err
		}

		c.line.reset()
		err := c.parser.ReadLine(c.line)
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil && !logs.IsParseError(err) {
			return n, err
		}

		c.metrics.requests.add(1)
		if err == nil && !c.line.empty() {
			c.countLine(c.line)
			continue
		}
		c.metrics.unmatched.add(1)
		if err != nil && !loggedUnmatched {
			loggedUnmatched = true
			c.Limit("weblog:unmatched", 1, time.Hour).Infof("unmatched line: %v (parser: %s)", err, c.parser.Info())
		}
	}
}

func (c *Collector) countLine(line *logLine) {
	if line.respCode == http.StatusSwitchingProtocols {
		// The time of such a request is the lifetime of the connection: https://github.com/netdata/netdata/issues/17716
		line.reqProcTime = emptyNumber
	}
	var code string
	if line.hasRespCode() {
		code = strconv.Itoa(line.respCode)
		c.metrics.responses.add(line.respCode, code)
	}
	c.countRequest(line)
	c.countConnection(line)
	c.metrics.traffic.add(line)
	if line.hasUpsRespTime() {
		c.metrics.upstreamTime.add(line.upsRespTime)
	}
	c.countURLPattern(line, code)
	for _, field := range line.custom.values {
		c.countCustomField(field)
	}
}

func (c *Collector) countRequest(line *logLine) {
	if line.hasVhost() {
		c.countLoggedValue(c.metrics.vhosts, line.vhost)
	}
	if line.hasPort() {
		c.metrics.ports.inc(line.port)
	}
	if line.hasReqScheme() {
		c.metrics.schemes.inc(line.reqScheme)
	}
	if line.hasReqMethod() {
		c.metrics.methods.inc(line.reqMethod)
	}
	if line.hasReqProto() {
		c.metrics.versions.inc(line.reqProto)
	}
}

func (c *Collector) countConnection(line *logLine) {
	if line.hasReqClient() {
		c.metrics.clients.add(line.reqClient)
	}
	if line.hasSSLProto() {
		c.metrics.sslProtocols.inc(line.sslProto)
	}
	if line.hasSSLCipherSuite() {
		c.countLoggedValue(c.metrics.sslCiphers, line.sslCipherSuite)
	}
}

// countLoggedValue counts a value that the parser takes from the log without checking it.
func (c *Collector) countLoggedValue(totals *totalsByLabel, value string) {
	if !totals.inc(value) {
		// Do not log the value: it can be any text from the log file.
		c.Limit("weblog:invalid-dimension", 1, time.Hour).
			Warning("a host name or SSL cipher has a space, not counting it as a dimension")
	}
}

func (c *Collector) countURLPattern(line *logLine, code string) {
	if !line.hasReqURL() {
		return
	}
	i := firstMatch(c.urlPatterns, line.reqURL)
	if i < 0 {
		return
	}
	c.metrics.urlPatterns.inc(c.urlPatterns[i].name)

	m := c.metrics.urlPatternDetails[i]
	if code != "" {
		m.codes.inc(code)
	}
	if line.hasReqMethod() {
		m.methods.inc(line.reqMethod)
	}
	m.traffic.add(line)
}

func (c *Collector) countCustomField(field customValue) {
	if patterns, ok := c.customFields[field.name]; ok {
		if i := firstMatch(patterns, field.value); i >= 0 {
			c.metrics.customFields[field.name].inc(patterns[i].name)
		}
		return
	}

	value, err := strconv.ParseFloat(field.value, 64)
	if err != nil {
		return
	}
	if m, ok := c.metrics.customTimeFields[field.name]; ok {
		if isTimeValid(value) {
			// The summary takes the time as logged. Only the histogram knows that a time with a dot is in seconds.
			m.summary.add(value)
			m.histogram.add(value * timeMultiplier(field.value) / 1e6)
		}
	} else if m, ok := c.metrics.customNumericFields[field.name]; ok {
		m.summary.add(value * m.multiplier)
	}
}

// firstMatch returns the index of the first pattern that matches value, or -1.
func firstMatch(patterns []*pattern, value string) int {
	for i, p := range patterns {
		if p.MatchString(value) {
			return i
		}
	}
	return -1
}
