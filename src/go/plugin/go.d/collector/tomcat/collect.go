// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) queryServerStatus(ctx context.Context) (*serverStatusResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/manager/status")
	if err != nil {
		return nil, fmt.Errorf("create Tomcat status request: %w", err)
	}
	req.URL.RawQuery = "XML=true"

	var status serverStatusResponse
	if err := web.DoHTTP(c.httpClient).RequestXML(req, &status); err != nil {
		return nil, err
	}
	if len(status.Connectors) == 0 {
		return nil, errors.New("Tomcat server status contains no connectors")
	}

	return &status, nil
}
