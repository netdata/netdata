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
	var unavailable bool // the status came with HTTP 503

	err = web.DoHTTP(c.httpClient).
		OnNokCode(func(resp *http.Response) (bool, error) {
			unavailable = isUnavailableWithStatus(resp)
			return unavailable, nil
		}).
		RequestJSON(req, &services)

	var jvm *jvmMetrics
	if err == nil {
		jvm, err = findJVMMetrics(&services)
	}
	if err != nil && unavailable {
		return nil, fmt.Errorf("%s '%s' returned HTTP status code: %d (%w)",
			req.Method, req.URL.Redacted(), http.StatusServiceUnavailable, err)
	}
	return jvm, err
}

func findJVMMetrics(services *servicesResponse) (*jvmMetrics, error) {
	if services.StatusService == nil {
		return nil, errNoStatusService
	}
	jvm := services.StatusService.Status.Experimental.JVMMetrics
	if jvm == nil {
		return nil, errNoJVMMetrics
	}
	return jvm, nil
}

// isUnavailableWithStatus reports whether the response is the HTTP 503 that Puppet Server sends, with the whole status in
// JSON, while it cannot confirm that all its services run. The 503 of a reverse proxy is usually an HTML page.
func isUnavailableWithStatus(resp *http.Response) bool {
	if resp.StatusCode != http.StatusServiceUnavailable {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}
