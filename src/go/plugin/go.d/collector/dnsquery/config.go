// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/miekg/dns"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

type Config struct {
	Vnode       string                    `yaml:"vnode,omitempty"        json:"vnode"`
	UpdateEvery int                       `yaml:"update_every,omitempty" json:"update_every"`
	Timeout     confopt.Duration          `yaml:"timeout,omitempty"      json:"timeout"`
	Domains     []string                  `yaml:"domains"                json:"domains"`
	Servers     []string                  `yaml:"servers"                json:"servers"`
	Network     confopt.Enum[networkSpec] `yaml:"network,omitempty"      json:"network"`
	// RecordType is the deprecated single-type form of RecordTypes; it adds one more type.
	RecordType  string   `yaml:"record_type,omitempty"  json:"record_type"`
	RecordTypes []string `yaml:"record_types,omitempty" json:"record_types"`
	Port        int      `yaml:"port,omitempty"         json:"port"`
}

// The DNS transports, named as github.com/miekg/dns expects them.
const (
	networkUDP    = "udp"
	networkTCP    = "tcp"
	networkTCPTLS = "tcp-tls"
)

type networkSpec struct{}

func (networkSpec) Values() []string { return []string{networkUDP, networkTCP, networkTCPTLS} }
func (networkSpec) Default() string  { return networkUDP }

// queryTypes are the record types a job can query, by their name in record_types.
var queryTypes = map[string]uint16{
	"A":     dns.TypeA,
	"AAAA":  dns.TypeAAAA,
	"ANY":   dns.TypeANY,
	"CNAME": dns.TypeCNAME,
	"MX":    dns.TypeMX,
	"NS":    dns.TypeNS,
	"PTR":   dns.TypePTR,
	"SOA":   dns.TypeSOA,
	"SPF":   dns.TypeSPF,
	"SRV":   dns.TypeSRV,
	"TXT":   dns.TypeTXT,
}

func (c *Collector) validateConfig() error {
	if len(c.Domains) == 0 {
		return errors.New("no domains specified")
	}
	if err := c.Network.Validate(); err != nil {
		return fmt.Errorf("network: %w", err)
	}
	if err := validateServers(c.Servers); err != nil {
		return err
	}
	if c.RecordType != "" {
		c.Warning("'record_type' config option is deprecated, use 'record_types' instead")
	}
	return validateRecordTypes(c.recordTypes())
}

// recordTypes returns the record types to query: record_types plus the deprecated record_type when it is not listed.
func (c *Collector) recordTypes() []string {
	if c.RecordType == "" || slices.Contains(c.RecordTypes, c.RecordType) {
		return c.RecordTypes
	}
	return append(slices.Clip(c.RecordTypes), c.RecordType)
}

func validateRecordTypes(types []string) error {
	if len(types) == 0 {
		return errors.New("no record types specified")
	}
	for i, name := range types {
		if _, ok := queryTypes[name]; !ok {
			return fmt.Errorf("unknown record type %q", name)
		}
		if slices.Contains(types[:i], name) {
			return fmt.Errorf("record type %q is listed twice", name)
		}
	}
	return nil
}

// validateServers rejects servers that would share charts: the chart ID of a server replaces its dots with underscores.
func validateServers(servers []string) error {
	seen := make(map[string]string, len(servers))
	for _, server := range servers {
		if strings.IndexFunc(server, unicode.IsSpace) >= 0 {
			return fmt.Errorf("server %q contains whitespace", server)
		}
		id := strings.ReplaceAll(server, ".", "_")
		if prev, ok := seen[id]; ok {
			if prev == server {
				return fmt.Errorf("server %q is listed twice", server)
			}
			return fmt.Errorf("servers %q and %q would share the same charts", prev, server)
		}
		seen[id] = server
	}
	return nil
}
