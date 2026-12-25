// SPDX-License-Identifier: GPL-3.0-or-later

package lighttpd

import (
	"context"
	"fmt"
	"io"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) fetchServerStatus(ctx context.Context) (*serverStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	var status *serverStatus
	err = web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) (err error) {
		status, err = parseServerStatus(body)
		return err
	})
	if err != nil {
		return nil, err
	}
	if status.isEmpty() {
		return nil, fmt.Errorf("no Lighttpd status in the response from '%s':"+
			" check that 'url' is the address of the mod_status page", c.RedactedURL())
	}
	return status, nil
}
