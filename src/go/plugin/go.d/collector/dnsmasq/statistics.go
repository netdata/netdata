// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/miekg/dns"
)

// statistics holds one poll of dnsmasq. A statistic that dnsmasq did not return stays absent.
type statistics struct {
	queries       reading // forwarded to the upstream servers, summed over all servers
	failedQueries reading
	cacheSize     reading
	insertions    reading
	evictions     reading
	hits          reading
	misses        reading
}

type reading struct {
	value   int64
	present bool
}

// parse stores the statistic that a TXT record answers, by the first label of the record name. Records of other
// names are ignored.
func (s *statistics) parse(record *dns.TXT) error {
	name, _, ok := strings.Cut(record.Hdr.Name, ".")
	if !ok {
		return nil
	}
	if name == "servers" {
		return s.parseServers(record.Txt)
	}
	if r := s.cacheReading(name); r != nil {
		return r.parseSingle(record.Txt)
	}
	return nil
}

func (s *statistics) cacheReading(name string) *reading {
	switch name {
	case "cachesize":
		return &s.cacheSize
	case "insertions":
		return &s.insertions
	case "evictions":
		return &s.evictions
	case "hits":
		return &s.hits
	case "misses":
		return &s.misses
	default:
		return nil
	}
}

// parseServers sums the counts of the upstream servers, one TXT string per server: "<address>#<port> <queries>
// <failed queries>". dnsmasq answers without strings when it has no upstream servers; the readings then stay absent.
func (s *statistics) parseServers(entries []string) error {
	for _, entry := range entries {
		fields := strings.Fields(entry)
		if len(fields) != 3 {
			return fmt.Errorf("server entry %q: expected an address and two counts", entry)
		}
		queries, err := parseCount(fields[1])
		if err != nil {
			return fmt.Errorf("queries: %w", err)
		}
		failed, err := parseCount(fields[2])
		if err != nil {
			return fmt.Errorf("failed queries: %w", err)
		}
		s.queries.add(queries)
		s.failedQueries.add(failed)
	}
	return nil
}

func (r *reading) parseSingle(values []string) error {
	if len(values) != 1 {
		return errors.New("expected a single value")
	}
	v, err := parseCount(values[0])
	if err != nil {
		return err
	}
	*r = reading{
		value:   v,
		present: true,
	}
	return nil
}

func (r *reading) add(v int64) {
	r.value += v
	r.present = true
}

// parseCount parses a count as dnsmasq prints it: a decimal integer.
func parseCount(s string) (int64, error) {
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid count %q", s)
	}
	return v, nil
}
