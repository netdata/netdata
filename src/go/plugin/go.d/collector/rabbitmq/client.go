// SPDX-License-Identifier: GPL-3.0-or-later

package rabbitmq

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathWhoami    = "/api/whoami"
	urlPathClusterID = "/api/global-parameters/internal_cluster_id"
	urlPathOverview  = "/api/overview"
	urlPathNodes     = "/api/nodes"
	urlPathVhosts    = "/api/vhosts"
	urlPathQueues    = "/api/queues"
)

// fetchJSON sends a GET request for urlPath of the management API and decodes the JSON response. On failure it
// returns the zero value, never the rows decoded before a malformed one.
func fetchJSON[T any](ctx context.Context, c *Collector, urlPath string) (T, error) {
	var zero, result T
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPath)
	if err != nil {
		return zero, err
	}
	if err := web.DoHTTP(c.httpClient).OnNokCode(readRabbitMQError).RequestJSON(req, &result); err != nil {
		return zero, err
	}
	return result, nil
}

// readRabbitMQError adds the reason that RabbitMQ gives in the body of a failed request, such as
// {"error":"not_authorized","reason":"Login failed"}, to the error.
func readRabbitMQError(resp *http.Response) (bool, error) {
	var body struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err == nil && body.Error != "" {
		return false, fmt.Errorf("error '%s', reason '%s'", body.Error, body.Reason)
	}
	return false, nil
}
