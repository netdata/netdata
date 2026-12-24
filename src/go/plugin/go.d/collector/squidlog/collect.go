// SPDX-License-Identifier: GPL-3.0-or-later

package squidlog

import (
	"context"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func (c *Collector) collectLogLines(ctx context.Context) (int, error) {
	for n := 0; ; n++ {
		if err := ctx.Err(); err != nil {
			return n, err
		}
		c.line.reset()
		err := c.parser.ReadLine(c.line)
		if err == io.EOF {
			return n, nil
		}
		if err != nil && !logs.IsParseError(err) {
			return n, err
		}
		c.mx.requests.value++
		if err != nil || c.line.empty() {
			c.mx.unmatched.value++
			continue
		}
		c.collectLogLine()
	}
}

func (c *Collector) collectLogLine() {
	l, m := c.line, c.mx
	if l.hasRespTime() && m.responseTime != nil {
		m.timing.add(float64(l.respTime))
	}
	if l.hasClientAddress() && m.clients != nil {
		m.clients.Insert([]byte(l.clientAddr))
	}
	if l.hasCacheCode() && m.cache != nil {
		c.collectCacheCode(l.cacheCode)
	}
	if l.hasHTTPCode() && m.http != nil {
		c.collectHTTPCode(l.httpCode)
	}
	if l.hasRespSize() {
		m.bytesSent.value += float64(l.respSize)
	}
	if l.hasReqMethod() {
		c.increment(m.methods, l.reqMethod)
	}
	if l.hasHierCode() {
		c.increment(m.hierarchy, strings.TrimPrefix(l.hierCode, "HIER_"))
	}
	if l.hasServerAddress() {
		c.increment(m.servers, l.serverAddr)
	}
	if l.hasMimeType() {
		c.increment(m.mimeTypes, l.mimeType)
	}
}

func (c *Collector) increment(d breakdown, name string) {
	if d.counter == nil {
		return
	}
	t := d.totals[name]
	if t == nil {
		// Reject whitespace as in the original chart IDs. Never log the input.
		if strings.IndexFunc(name, unicode.IsSpace) >= 0 {
			c.Limit("squidlog:invalid-dimension", 1, time.Hour).Warning("skipping invalid dimension")
			return
		}
		// A CSV field can share storage with the whole record.
		name = strings.Clone(name)
		t = &total{
			counter: d.counter.WithLabelValues(name),
		}
		d.totals[name] = t
	}
	t.value++
}

func (c *Collector) collectHTTPCode(code int) {
	h := c.mx.http
	// Squid accepts 000 (no HTTP response) and Squid-specific errors through 603.
	switch {
	case code < 300, code == 304, code == 401, code == 429:
		h.success++
	case code < 400:
		h.redirect++
	case code < 500:
		h.bad++
	default:
		h.failure++
	}
	h.classes[code/100]++
	// Bind each status code once to avoid allocating a string per record.
	t := h.codes[code]
	if t == nil {
		t = &total{
			counter: h.byCode.WithLabelValues(strconv.Itoa(code)),
		}
		h.codes[code] = t
	}
	t.value++
}

func (c *Collector) collectCacheCode(code string) {
	cache := c.mx.cache
	c.increment(cache.codes, code)
	// Count every occurrence, including repeated tags in one result code.
	for tag := range strings.SplitSeq(code, "_") {
		switch tag {
		case "TCP", "UDP", "NONE":
			c.increment(cache.transport, tag)
		case "CF", "CLIENT", "IMS", "ASYNC", "SWAPFAIL", "REFRESH", "SHARED", "REPLY":
			c.increment(cache.handling, tag)
		case "NEGATIVE", "STALE", "OFFLINE", "INVALID", "FAIL", "MODIFIED", "UNMODIFIED", "REDIRECT":
			c.increment(cache.object, tag)
		case "HIT", "MEM", "MISS", "DENIED", "NOFETCH", "TUNNEL":
			c.increment(cache.source, tag)
		case "ABORTED", "TIMEOUT", "IGNORED":
			c.increment(cache.errors, tag)
		}
	}
}
