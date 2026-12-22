// SPDX-License-Identifier: GPL-3.0-or-later

package puppet

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"net/http"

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
	if err := web.DoHTTP(c.httpClient).OnNokCode(acceptNotRunning).RequestJSON(req, &services); err != nil {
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

// acceptNotRunning accepts the HTTP 503 that Puppet Server sends, with the whole status in JSON, while any of its services
// is not running. The 503 of a reverse proxy, usually an HTML page, stays an error.
func acceptNotRunning(resp *http.Response) (bool, error) {
	if resp.StatusCode != http.StatusServiceUnavailable {
		return false, nil
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json", nil
}
