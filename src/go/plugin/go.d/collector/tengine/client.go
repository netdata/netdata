// SPDX-License-Identifier: GPL-3.0-or-later

package tengine

import (
	"context"
	"fmt"
	"io"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) fetchReqstat(ctx context.Context) (*reqstatTotals, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	var totals *reqstatTotals
	err = web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) (err error) {
		totals, err = parseReqstat(body)
		return err
	})
	if err != nil {
		return nil, err
	}
	return totals, nil
}
