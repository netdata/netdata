// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"context"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) fetchSummary(ctx context.Context) (*ftlAPIStatsSummaryResponse, error) {
	if err := c.checkAuthSession(ctx); err != nil {
		return nil, fmt.Errorf("check auth session: %w", err)
	}
	if c.auth == nil {
		auth, err := c.getAuthSession(ctx)
		if err != nil {
			return nil, fmt.Errorf("authenticate: %w", err)
		}
		c.auth = auth
	}

	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathAPIStatsSummary)
	if err != nil {
		return nil, fmt.Errorf("create stats summary request: %w", err)
	}
	req.Header.Set("X-FTL-SID", c.auth.Session.Sid)
	req.Header.Set("X-FTL-CSRF", c.auth.Session.Csrf)

	var resp ftlAPIStatsSummaryResponse
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &resp); err != nil {
		if web.IsStatusCode(err, http.StatusUnauthorized) {
			c.auth = nil
		}
		return nil, fmt.Errorf("get stats summary: %w", err)
	}
	if resp.Took == nil {
		return nil, fmt.Errorf("unexpected response from %s", req.URL.Redacted())
	}

	return &resp, nil
}
