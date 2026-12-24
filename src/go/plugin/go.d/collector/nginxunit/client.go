// SPDX-License-Identifier: GPL-3.0-or-later

package nginxunit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// urlPathStatus is the path of the Status API, which Unit has since version 1.28.0 (https://unit.nginx.org/statusapi/).
const urlPathStatus = "/status"

var errNotUnitStatus = errors.New("the response is not an NGINX Unit status")

type (
	statusResponse struct {
		Connections *connectionStats `json:"connections"`
		Requests    *requestStats    `json:"requests"`
	}
	connectionStats struct {
		Accepted int64 `json:"accepted"`
		Closed   int64 `json:"closed"`
		Active   int64 `json:"active"`
		Idle     int64 `json:"idle"`
	}
	requestStats struct {
		Total int64 `json:"total"`
	}
)

func (c *Collector) fetchStatus(ctx context.Context) (*statusResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStatus)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	var status statusResponse
	if err := web.DoHTTP(c.httpClient).OnNokCode(readUnitError).RequestJSON(req, &status); err != nil {
		return nil, err
	}
	if status.Connections == nil || status.Requests == nil {
		return nil, dyncfg.NewPublicError(errNotUnitStatus.Error(), errNotUnitStatus)
	}
	return &status, nil
}

// readUnitError returns the reason that Unit sends with a failed request, for example {"error": "Invalid path."}.
func readUnitError(resp *http.Response) (bool, error) {
	var reply struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || reply.Error == "" {
		return false, nil
	}
	return false, errors.New(reply.Error)
}
