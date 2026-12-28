// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"context"
	"encoding/xml"
	"fmt"

	"golang.org/x/net/html/charset"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathStatus  = "/_status"
	urlQueryStatus = "format=xml&level=full"
)

// fetchStatus requests the status of the Monit server and all its service checks.
func (c *Collector) fetchStatus(ctx context.Context) (*monitStatus, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStatus)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}
	req.URL.RawQuery = urlQueryStatus

	// Monit declares the ISO-8859-1 encoding, which the XML decoder cannot read by itself.
	decodeCharset := func(d *xml.Decoder) { d.CharsetReader = charset.NewReaderLabel }

	var status monitStatus
	if err := web.DoHTTP(c.httpClient).RequestXML(req, &status, decodeCharset); err != nil {
		return nil, fmt.Errorf("request status: %w", err)
	}
	if status.Server == nil {
		return nil, fmt.Errorf("'%s' returned no Monit server status", req.URL.Redacted())
	}
	return &status, nil
}
