// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) queryJVMMetrics(ctx context.Context) (*jvmMetrics, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/status/v1/services")
	if err != nil {
		return nil, fmt.Errorf("create Puppet status request: %w", err)
	}
	req.URL.RawQuery = "level=debug"

	var resp statusServiceResponse
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &resp); err != nil {
		return nil, err
	}
	if resp.StatusService == nil {
		return nil, errors.New("unexpected response: not puppet service status data")
	}

	jvm := resp.StatusService.Status.Experimental.JVMMetrics
	if jvm == nil {
		return nil, errors.New("no metrics collected")
	}
	return jvm, nil
}
