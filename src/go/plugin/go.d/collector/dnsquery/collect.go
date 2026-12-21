// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"context"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/miekg/dns"
)

// collect picks one configured domain at random and sends every query for it at once.
func (c *Collector) collect(ctx context.Context) error {
	domain := dns.Fqdn(c.Domains[rand.IntN(len(c.Domains))])

	var wg sync.WaitGroup
	for _, q := range c.queries {
		wg.Go(func() { q.observe(c.exchange(ctx, q, domain)) })
	}
	wg.Wait()

	return ctx.Err()
}

// exchange sends one query and classifies the outcome. The time of an answer with an error code is still measured.
func (c *Collector) exchange(ctx context.Context, q query, domain string) (string, time.Duration) {
	msg := new(dns.Msg).SetQuestion(domain, q.qtype)
	resp, rtt, err := c.dnsClient.ExchangeContext(ctx, msg, q.address)
	switch {
	case err != nil:
		c.Debugf("query %s %s at %s: %v", domain, q.recordType, q.address, err)
		return statusNetworkError, 0
	case resp.Rcode != dns.RcodeSuccess:
		c.Debugf("query %s %s at %s: response code %s (%d)",
			domain, q.recordType, q.address, dns.RcodeToString[resp.Rcode], resp.Rcode)
		return statusDNSError, rtt
	default:
		return statusSuccess, rtt
	}
}
