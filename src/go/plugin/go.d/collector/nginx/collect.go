// SPDX-License-Identifier: GPL-3.0-or-later

package nginx

import (
	"context"
	"fmt"
	"io"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) fetchStubStatus(ctx context.Context) (*stubStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request: %w", err)
	}

	var status *stubStatus
	err = web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) (err error) {
		status, err = parseStubStatus(body)
		return err
	})
	if err != nil {
		return nil, err
	}

	return status, nil
}
