// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/miekg/dns"
)

type statistics struct {
	queries, failedQueries reading
	cacheSize              reading
	insertions, evictions  reading
	hits, misses           reading
}

type reading struct {
	value   int64
	present bool
}

func (c *Collector) collect(ctx context.Context) (statistics, error) {
	// auth.bind is unavailable on builds without authoritative DNS support.
	questions := []string{
		"servers.bind.",
		"cachesize.bind.",
		"insertions.bind.",
		"evictions.bind.",
		"hits.bind.",
		"misses.bind.",
	}

	var stats statistics
	for _, question := range questions {
		if err := ctx.Err(); err != nil {
			return statistics{}, err
		}
		resp, err := c.query(ctx, question)
		if err != nil {
			return statistics{}, fmt.Errorf("query %s at %s: %w", question, c.Address, err)
		}

		for _, answer := range resp.Answer {
			if txt, ok := answer.(*dns.TXT); ok {
				if err := stats.parse(txt); err != nil {
					return statistics{}, fmt.Errorf("parse %s from %s: %w", question, c.Address, err)
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return statistics{}, err
	}
	if stats == (statistics{}) {
		return statistics{}, fmt.Errorf("no metrics collected from %s", c.Address)
	}
	return stats, nil
}

func (s *statistics) parse(txt *dns.TXT) error {
	name, _, ok := strings.Cut(txt.Hdr.Name, ".")
	if !ok {
		return nil
	}

	var dst *reading
	switch name {
	case "servers":
		return s.parseServers(txt.Txt)
	case "cachesize":
		dst = &s.cacheSize
	case "insertions":
		dst = &s.insertions
	case "evictions":
		dst = &s.evictions
	case "hits":
		dst = &s.hits
	case "misses":
		dst = &s.misses
	default:
		return nil
	}

	if len(txt.Txt) != 1 {
		return errors.New("expected a single cache statistic")
	}
	value, err := parseValue(txt.Txt[0])
	if err != nil {
		return err
	}
	*dst = reading{
		value:   value,
		present: true,
	}
	return nil
}

func (s *statistics) parseServers(entries []string) error {
	// Each TXT string contains the server address, queries and failures.
	for _, entry := range entries {
		parts := strings.Fields(entry)
		if len(parts) != 3 {
			return errors.New("expected a server address and two counts")
		}
		queries, err := parseValue(parts[1])
		if err != nil {
			return fmt.Errorf("queries: %w", err)
		}
		failed, err := parseValue(parts[2])
		if err != nil {
			return fmt.Errorf("failed queries: %w", err)
		}
		s.queries.value += queries
		s.failedQueries.value += failed
		s.queries.present = true
		s.failedQueries.present = true
	}
	return nil
}

func parseValue(raw string) (int64, error) {
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("invalid numeric value")
	}
	return int64(v), nil
}

func (c *Collector) query(ctx context.Context, question string) (*dns.Msg, error) {
	msg := &dns.Msg{
		MsgHdr: dns.MsgHdr{
			Id:               dns.Id(),
			RecursionDesired: true,
		},
		Question: []dns.Question{
			{Name: question, Qtype: dns.TypeTXT, Qclass: dns.ClassCHAOS},
		},
	}

	r, _, err := c.dnsClient.ExchangeContext(ctx, msg, c.Address)
	if err != nil {
		return nil, err
	}
	if r == nil {
		return nil, errors.New("empty DNS response")
	}
	if r.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("response code %s (%d)", dns.RcodeToString[r.Rcode], r.Rcode)
	}
	return r, nil
}
