// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"context"
	"math/rand/v2"
	"sync"

	"github.com/miekg/dns"
)

func (c *Collector) collect(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.dnsClient == nil {
		c.dnsClient = c.newDNSClient(c.Network, c.Timeout.Duration())
	}

	domain := dns.Fqdn(c.Domains[rand.IntN(len(c.Domains))])
	c.Debugf("current domain: %s", domain)

	var wg sync.WaitGroup
	for _, q := range c.queries {
		wg.Go(func() {
			msg := new(dns.Msg).SetQuestion(domain, q.qtype)
			resp, rtt, err := c.dnsClient.ExchangeContext(ctx, msg, q.address)
			status := statusSuccess
			switch {
			case err != nil:
				c.Debugf("querying %s for %s %s: %v", q.address, domain, q.recordType, err)
				status = statusNetworkError
			case resp != nil && resp.Rcode != dns.RcodeSuccess:
				c.Debugf("invalid answer from %s for %s %s (rcode %d)", q.address, domain, q.recordType, resp.Rcode)
				status = statusDNSError
			}
			q.write(status, rtt)
		})
	}
	wg.Wait()
	return ctx.Err()
}
