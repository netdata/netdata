// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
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
		c.Limit("squidlog:partial-read", 1, time.Hour).Warningf("read log after %d lines: %v", n, err)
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
			c.Limit("squidlog:unmatched", 1, time.Hour).Infof("unmatched line: %v (parser: %s)", err, c.parser.Info())
		}
	}
}

func (c *Collector) countLine(line *logLine) {
	m := c.metrics
	m.addFields(line)

	if line.hasRespTime() {
		m.responseTime.add(float64(line.respTime) * 1000)
	}
	if line.hasClientAddress() {
		m.clients.add(line.clientAddr)
	}
	if line.hasCacheCode() {
		m.cache.add(line.cacheCode)
	}
	if line.hasHTTPCode() {
		m.responses.add(line.httpCode)
	}
	if line.hasRespSize() {
		m.bytesSent.add(float64(line.respSize))
	}
	if line.hasReqMethod() {
		m.methods.inc(line.reqMethod)
	}
	if line.hasHierCode() {
		m.hierarchy.inc(strings.TrimPrefix(line.hierCode, "HIER_"))
	}
	if line.hasMimeType() {
		m.mimeTypes.inc(line.mimeType)
	}
	if line.hasServerAddress() && !m.servers.inc(line.serverAddr) {
		// Do not log the address: it can be any text from the log file.
		c.Limit("squidlog:invalid-dimension", 1, time.Hour).
			Warning("a server address has a space, not counting it as a dimension")
	}
}
