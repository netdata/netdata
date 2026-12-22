// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	fcgiclient "github.com/kanocz/fcgi_client"
)

// fastCGIClient requests the status page from the listening socket of the pool, without a web server.
type fastCGIClient struct {
	network    string
	address    string
	statusPath string
	timeout    time.Duration
}

func newFastCGIClient(network, address, statusPath string, timeout time.Duration) *fastCGIClient {
	return &fastCGIClient{
		network:    network,
		address:    address,
		statusPath: statusPath,
		timeout:    timeout,
	}
}

func (c *fastCGIClient) fetchStatus(ctx context.Context) (*poolStatus, error) {
	body, err := c.requestStatusPage()
	// The FastCGI library takes no context: only the timeout ends a request early.
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}

	status, err := decodeJSON(bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("decode the FastCGI response from '%s': %w", c.address, err)
	}
	return status, nil
}

func (c *fastCGIClient) requestStatusPage() ([]byte, error) {
	conn, err := fcgiclient.DialTimeout(c.network, c.address, c.timeout)
	if err != nil {
		return nil, fmt.Errorf("connect to PHP-FPM: %w", err)
	}
	defer conn.Close()

	if err := conn.SetTimeout(c.timeout); err != nil {
		return nil, fmt.Errorf("set FastCGI request timeout: %w", err)
	}

	resp, err := conn.Get(c.requestParams())
	if err != nil {
		return nil, fmt.Errorf("FastCGI request to '%s': %w", c.address, err)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read the FastCGI response from '%s': %w", c.address, err)
	}

	// PHP-FPM starts the response with a "Status:" header unless the status is 200. The library reads the first
	// header as an HTTP status line, so any other header leaves no valid status code.
	if resp.Proto == "Status:" && resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PHP-FPM at '%s' returned '%s' for '%s'", c.address, resp.Status, c.statusPath)
	}

	return body, nil
}

func (c *fastCGIClient) requestParams() map[string]string {
	return map[string]string{
		"SCRIPT_NAME":     c.statusPath,
		"SCRIPT_FILENAME": c.statusPath,
		"QUERY_STRING":    "json&full",
		"REQUEST_METHOD":  http.MethodGet,
		"CONTENT_TYPE":    "application/json",
		"REMOTE_ADDR":     "127.0.0.1",
		"SERVER_PROTOCOL": "HTTP/1.1",
		"SERVER_SOFTWARE": "Netdata",
	}
}

func (c *fastCGIClient) closeIdleConnections() {}
