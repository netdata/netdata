// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// httpClient requests the status page from the web server in front of PHP-FPM.
type httpClient struct {
	client  *http.Client
	request web.RequestConfig
}

func newHTTPClient(ctx context.Context, cfg web.HTTPConfig) (*httpClient, error) {
	client, err := web.NewHTTPClient(ctx, cfg.ClientConfig)
	if err != nil {
		return nil, err
	}
	return &httpClient{
		client:  client,
		request: cfg.RequestConfig,
	}, nil
}

func (c *httpClient) fetchStatus(ctx context.Context) (*poolStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.request)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	// The query of the URL decides the format in which PHP-FPM answers.
	decode := decodeText
	if req.URL.Query().Has("json") {
		decode = decodeJSON
	}

	var status *poolStatus
	err = web.DoHTTP(c.client).Request(req, func(body io.Reader) (err error) {
		status, err = decode(body)
		return err
	})
	if err != nil {
		return nil, err
	}
	return status, nil
}

func (c *httpClient) closeIdleConnections() { c.client.CloseIdleConnections() }
