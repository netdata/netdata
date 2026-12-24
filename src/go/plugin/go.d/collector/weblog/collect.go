// SPDX-License-Identifier: GPL-3.0-or-later

package weblog

import (
	"context"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/logs"
)

func (c *Collector) collectLogLines(ctx context.Context) (int, error) {
	loggedUnmatched := false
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
		c.mx.requests++
		if err != nil || c.line.empty() {
			if err != nil && !loggedUnmatched {
				loggedUnmatched = true
				c.Limit("weblog:unmatched", 1, time.Hour).Infof("unmatched line: %v (parser: %s)", err, c.parser.Info())
			}
			c.mx.unmatched++
			continue
		}
		c.collectLogLine()
	}
}

func (c *Collector) collectLogLine() {
	l, m := c.line, c.mx
	// Switching protocols measures the connection lifetime (issue 17716).
	if l.respCode == http.StatusSwitchingProtocols {
		l.reqProcTime = emptyNumber
	}
	if l.hasVhost() {
		c.addDimension(m.vhosts, l.vhost)
	}
	if l.hasPort() {
		m.ports.add(l.port)
	}
	if l.hasReqMethod() {
		m.methods.add(l.reqMethod)
	}
	if l.hasReqProto() {
		m.versions.add(l.reqProto)
	}
	if l.hasSSLProto() {
		m.sslProtocols.add(l.sslProto)
	}
	if l.hasSSLCipherSuite() {
		c.addDimension(m.ciphers, l.sslCipherSuite)
	}
	if l.hasReqScheme() {
		m.schemes.add(l.reqScheme)
	}
	if l.hasReqClient() && m.clients != nil {
		if strings.ContainsRune(l.reqClient, ':') {
			m.clients.ipv6++
			m.clients.unique6.Insert([]byte(l.reqClient))
		} else {
			// Hostnames count as IPv4, as in the original collector.
			m.clients.ipv4++
			m.clients.unique4.Insert([]byte(l.reqClient))
		}
	}
	var code string
	if l.hasRespCode() {
		code = strconv.Itoa(l.respCode)
		m.addResponse(l.respCode, code)
	}
	m.traffic.add(l)
	if l.hasUpsRespTime() {
		m.upstream.add(l.upsRespTime, l.upsRespTime)
	}
	if l.hasReqURL() {
		for _, p := range c.urlPatterns {
			if p.MatchString(l.reqURL) {
				m.matches.add(p.name)
				u := m.urls[p.name]
				u.traffic.add(l)
				if code != "" {
					u.codes.add(code)
				}
				if l.hasReqMethod() {
					u.methods.add(l.reqMethod)
				}
				break
			}
		}
	}
	for _, field := range l.custom.values {
		c.collectCustomField(field)
	}
}

// A rejected log value must never reach diagnostics or become a dimension.
func (c *Collector) addDimension(counts counts, value string) {
	if counts.totals == nil {
		return
	}
	d := counts.totals[value]
	if d == nil {
		if strings.IndexFunc(value, unicode.IsSpace) >= 0 {
			c.Limit("weblog:invalid-dimension", 1, time.Hour).Warning("skipping invalid dimension")
			return
		}
		d = counts.bind(value)
	}
	d.value++
}

func (m *metrics) addResponse(status int, code string) {
	if m.responses == nil {
		return
	}
	r := m.responses
	switch {
	case status < 300, status == 304, status == 401, status == 429:
		r.types.add("success")
	case status < 400:
		r.types.add("redirect")
	case status < 500:
		r.types.add("bad")
	case status < 600:
		r.types.add("error")
	}
	class := status / 100
	if class <= 5 {
		r.classes[class-1]++
	}
	if r.grouped {
		if class <= 5 {
			r.codes[class-1].add(code)
		}
	} else {
		r.codes[0].add(code)
	}
}

func (c *Collector) collectCustomField(field customValue) {
	m := c.mx
	if patterns, ok := c.customFields[field.name]; ok {
		for _, p := range patterns {
			if p.MatchString(field.value) {
				m.fields[field.name].add(p.name)
				break
			}
		}
		return
	}
	v, err := strconv.ParseFloat(field.value, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	if t, ok := m.times[field.name]; ok {
		// Custom summaries use the parsed value. Only histogram samples are normalized.
		if isTimeValid(v) {
			t.add(v, v*timeMultiplier(field.value))
		}
	} else if f, ok := m.numbers[field.name]; ok {
		f.add(v*f.multiplier, 0)
	}
}
