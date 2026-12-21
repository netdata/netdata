// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/miekg/dns"
)

func (c *Collector) initServers() error {
	if len(c.Servers) == 0 {
		servers, err := getResolvConfNameservers()
		if err != nil {
			return err
		}
		if len(servers) == 0 {
			return errors.New("no resolv conf nameservers")
		}
		c.Debugf("resolv conf nameservers: %v", servers)
		c.Servers = servers
	}

	// As in V1, reject servers that would share a chart after dots become underscores.
	seen := make(map[string]bool, len(c.Servers))
	for _, server := range c.Servers {
		if strings.IndexFunc(server, unicode.IsSpace) >= 0 {
			return fmt.Errorf("invalid whitespace in DNS server %q", server)
		}
		id := strings.ReplaceAll(server, ".", "_")
		if seen[id] {
			return fmt.Errorf("duplicate DNS server chart for %q", server)
		}
		seen[id] = true
	}
	return nil
}

func (c *Collector) initRecordTypes() (map[string]uint16, error) {
	types := make(map[string]uint16)
	for _, v := range c.RecordTypes {
		rtype, err := parseRecordType(v)
		if err != nil {
			return nil, err
		}
		if _, ok := types[v]; ok {
			return nil, fmt.Errorf("duplicate record type %q", v)
		}
		types[v] = rtype
	}

	return types, nil
}

func parseRecordType(recordType string) (uint16, error) {
	var rtype uint16

	switch recordType {
	case "A":
		rtype = dns.TypeA
	case "AAAA":
		rtype = dns.TypeAAAA
	case "ANY":
		rtype = dns.TypeANY
	case "CNAME":
		rtype = dns.TypeCNAME
	case "MX":
		rtype = dns.TypeMX
	case "NS":
		rtype = dns.TypeNS
	case "PTR":
		rtype = dns.TypePTR
	case "SOA":
		rtype = dns.TypeSOA
	case "SPF":
		rtype = dns.TypeSPF
	case "SRV":
		rtype = dns.TypeSRV
	case "TXT":
		rtype = dns.TypeTXT
	default:
		return 0, fmt.Errorf("unknown record type : %s", recordType)
	}

	return rtype, nil
}
