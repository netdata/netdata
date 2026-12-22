// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// https://docs.openvoxproject.org/openvox-server/latest/status-api/v1/services.html
const urlPathServices = "/status/v1/services"

var (
	errNoStatusService = errors.New("the response has no 'status-service', so it is not a Puppet Server status")
	errNoJVMMetrics    = errors.New("the 'status-service' in the response has no JVM metrics")
)

func (c *Collector) fetchJVMMetrics(ctx context.Context) (*jvmMetrics, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathServices)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}
	req.URL.RawQuery = "level=debug" // the only level with JVM metrics

	var services servicesResponse
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &services); err != nil {
		return nil, err
	}

	if services.StatusService == nil {
		return nil, errNoStatusService
	}
	jvm := services.StatusService.Status.Experimental.JVMMetrics
	if jvm == nil {
		return nil, errNoJVMMetrics
	}
	return jvm, nil
}
