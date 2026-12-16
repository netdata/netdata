// SPDX-License-Identifier: GPL-3.0-or-later

package whoisquery

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/araddon/dateparse"
	"github.com/likexian/whois"
	whoisparser "github.com/likexian/whois-parser"
)

var errNoExpirationDate = errors.New("no expiration date in the WHOIS record")

// whoisClient looks up the expiration date of one domain.
type whoisClient struct {
	client   *whois.Client
	domain   string
	extended bool // only the extended query returns the date
}

func newWhoisClient(domain string, timeout time.Duration) *whoisClient {
	// SetTimeout does not limit how long connecting takes. The dialer does, with 30 seconds by default.
	dialer := &net.Dialer{
		Timeout: timeout,
	}
	return &whoisClient{
		client: whois.NewClient().SetDialer(dialer).SetTimeout(timeout),
		domain: domain,
	}
}

func (c *whoisClient) expirationDate(ctx context.Context) (time.Time, error) {
	if c.extended {
		return c.queryExtended(ctx)
	}

	date, err := c.query(ctx, c.domain)
	if !errors.Is(err, errNoExpirationDate) {
		return date, err
	}

	date, extendedErr := c.queryExtended(ctx)
	switch {
	case extendedErr == nil:
		c.extended = true
		return date, nil
	case errors.Is(extendedErr, errNoExpirationDate):
		return time.Time{}, err
	default:
		return time.Time{}, fmt.Errorf("%w, and the extended query failed: %w", err, extendedErr)
	}
}

// queryExtended asks for the full record. Some servers, such as the one of .name, leave the date out of the short one:
// https://github.com/netdata/netdata/issues/17907#issuecomment-2171758380
func (c *whoisClient) queryExtended(ctx context.Context) (time.Time, error) {
	return c.query(ctx, "= "+c.domain)
}

func (c *whoisClient) query(ctx context.Context, query string) (time.Time, error) {
	record, err := c.client.Whois(query)
	// The library does not accept a context, so a canceled query still runs to its end.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return time.Time{}, ctxErr
	}

	date, parseErr := parseExpirationDate(record)
	if parseErr == nil {
		// Even with an error: it can come from the server of the registrar, after the registry has sent the date.
		return date, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.Time{}, parseErr
}

func parseExpirationDate(record string) (time.Time, error) {
	info, err := whoisparser.Parse(record)
	if err != nil {
		return time.Time{}, err
	}
	if info.Domain.ExpirationDateInTime != nil {
		return *info.Domain.ExpirationDateInTime, nil
	}
	if info.Domain.ExpirationDate == "" {
		return time.Time{}, errNoExpirationDate
	}
	return dateparse.ParseAny(info.Domain.ExpirationDate)
}
