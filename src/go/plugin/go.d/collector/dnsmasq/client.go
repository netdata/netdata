// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/miekg/dns"
)

// dnsClient is the part of *dns.Client that the collector uses.
type dnsClient interface {
	ExchangeContext(ctx context.Context, msg *dns.Msg, address string) (*dns.Msg, time.Duration, error)
}

// queryTXT asks dnsmasq for the CHAOS TXT records of name and returns the TXT records of the answer.
func (c *Collector) queryTXT(ctx context.Context, name string) ([]*dns.TXT, error) {
	msg := &dns.Msg{
		MsgHdr: dns.MsgHdr{
			Id:               dns.Id(),
			RecursionDesired: true,
		},
		Question: []dns.Question{
			{Name: dns.Fqdn(name), Qtype: dns.TypeTXT, Qclass: dns.ClassCHAOS},
		},
	}

	resp, _, err := c.dnsClient.ExchangeContext(ctx, msg, c.Address)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("empty DNS response")
	}
	if resp.Rcode != dns.RcodeSuccess {
		return nil, fmt.Errorf("response code %s (%d)", dns.RcodeToString[resp.Rcode], resp.Rcode)
	}

	var records []*dns.TXT
	for _, answer := range resp.Answer {
		if txt, ok := answer.(*dns.TXT); ok {
			records = append(records, txt)
		}
	}
	return records, nil
}
