// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"context"
	"errors"
	"time"

	"github.com/araddon/dateparse"
	"github.com/likexian/whois"
	whoisparser "github.com/likexian/whois-parser"
)

var errNoExpirationDate = errors.New("no expiration date")

// whoisClient looks up the expiration date of one domain.
type whoisClient struct {
	client   *whois.Client
	domain   string
	extended bool // the domain needs an extended query
}

func newWhoisClient(domain string, timeout time.Duration) *whoisClient {
	return &whoisClient{
		client: whois.NewClient().SetTimeout(timeout),
		domain: domain,
	}
}

func (c *whoisClient) expirationDate(ctx context.Context) (time.Time, error) {
	if !c.extended {
		date, err := c.query(ctx, c.domain)
		if !errors.Is(err, errNoExpirationDate) {
			return date, err
		}
		c.extended = true
	}

	// Some servers, such as the one of .name, send the date only in reply to an extended query:
	// https://github.com/netdata/netdata/issues/17907#issuecomment-2171758380
	return c.query(ctx, "= "+c.domain)
}

func (c *whoisClient) query(ctx context.Context, query string) (time.Time, error) {
	// The library does not accept a context: a query in progress ends on its own timeout.
	if err := ctx.Err(); err != nil {
		return time.Time{}, err
	}

	record, err := c.client.Whois(query)
	if err != nil {
		return time.Time{}, err
	}
	info, err := whoisparser.Parse(record)
	if err != nil {
		return time.Time{}, err
	}
	return parseExpirationDate(info.Domain)
}

func parseExpirationDate(domain *whoisparser.Domain) (time.Time, error) {
	if domain.ExpirationDateInTime != nil {
		return *domain.ExpirationDateInTime, nil
	}
	if domain.ExpirationDate == "" {
		return time.Time{}, errNoExpirationDate
	}
	return dateparse.ParseAny(domain.ExpirationDate)
}
