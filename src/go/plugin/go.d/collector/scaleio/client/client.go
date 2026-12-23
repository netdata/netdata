// SPDX-License-Identifier: GPL-3.0-or-later

// Package client reads the instances and the statistics of a ScaleIO (VxFlex OS, PowerFlex) system from the REST
// API of its gateway.
//
// The gateway gets the data from the Metadata Manager (MDM). A login with the name and password of an MDM user returns
// a token. The other requests send it as the password of HTTP basic authentication. The token is valid until logout, for
// 8 hours at most, or until 10 minutes pass without a request.
package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	urlPathLogin              = "/api/login"
	urlPathLogout             = "/api/logout"
	urlPathInstances          = "/api/instances"
	urlPathSelectedStatistics = "/api/instances/querySelectedStatistics"
)

func New(ctx context.Context, clientConfig web.ClientConfig, requestConfig web.RequestConfig) (*Client, error) {
	httpClient, err := web.NewHTTPClient(ctx, clientConfig)
	if err != nil {
		return nil, err
	}
	return &Client{
		httpClient: httpClient,
		request:    requestConfig,
	}, nil
}

// Client is a session with one gateway. It is not safe for concurrent use.
type Client struct {
	httpClient *http.Client
	request    web.RequestConfig
	token      string
}

func (c *Client) LoggedIn() bool { return c.token != "" }

// Login gets a new token, after a logout if the client has one.
func (c *Client) Login(ctx context.Context) error {
	if c.LoggedIn() {
		_ = c.Logout(ctx)
	}

	token, err := c.requestToken(ctx)
	if err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	c.token = token
	return nil
}

// Logout makes the gateway forget the token. The client forgets it even if the request fails.
func (c *Client) Logout(ctx context.Context) error {
	if !c.LoggedIn() {
		return nil
	}

	req, err := c.newTokenRequest(ctx, http.MethodGet, urlPathLogout, nil)
	c.token = ""
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

// Close logs out and closes the connections to the gateway.
func (c *Client) Close(ctx context.Context) {
	_ = c.Logout(ctx)
	c.httpClient.CloseIdleConnections()
}

func (c *Client) Instances(ctx context.Context) (*Instances, error) {
	var instances Instances
	if err := c.requestJSON(ctx, http.MethodGet, urlPathInstances, nil, &instances); err != nil {
		return nil, err
	}
	return &instances, nil
}

func (c *Client) SelectedStatistics(ctx context.Context) (*SelectedStatistics, error) {
	query, err := json.Marshal(statisticsQuery)
	if err != nil {
		return nil, err
	}

	var stats SelectedStatistics
	if err := c.requestJSON(ctx, http.MethodPost, urlPathSelectedStatistics, query, &stats); err != nil {
		return nil, err
	}
	return &stats, nil
}

func (c *Client) requestToken(ctx context.Context) (string, error) {
	req, err := c.newRequest(ctx, c.request, http.MethodGet, urlPathLogin, nil)
	if err != nil {
		return "", err
	}

	var token string
	err = c.do(req, func(body io.Reader) error {
		token, err = decodeToken(body)
		return err
	})
	return token, explainLoginError(err)
}

// requestJSON logs in first if the client has no token. It logs in again and repeats the request once if the gateway no
// longer accepts the token.
func (c *Client) requestJSON(ctx context.Context, method, urlPath string, body []byte, dst any) error {
	if c.LoggedIn() {
		err := c.tryRequestJSON(ctx, method, urlPath, body, dst)
		if !hasStatus(err, http.StatusUnauthorized) {
			return err
		}
	}
	if err := c.Login(ctx); err != nil {
		return err
	}
	return explainTokenError(c.tryRequestJSON(ctx, method, urlPath, body, dst))
}

func (c *Client) tryRequestJSON(ctx context.Context, method, urlPath string, body []byte, dst any) error {
	req, err := c.newTokenRequest(ctx, method, urlPath, body)
	if err != nil {
		return err
	}
	return c.do(req, func(body io.Reader) error {
		return json.NewDecoder(body).Decode(dst)
	})
}

func (c *Client) newTokenRequest(ctx context.Context, method, urlPath string, body []byte) (*http.Request, error) {
	cfg := c.request
	cfg.Password = c.token
	return c.newRequest(ctx, cfg, method, urlPath, body)
}

// newRequest ignores the configured method and body: the API defines both for each path.
func (c *Client) newRequest(
	ctx context.Context,
	cfg web.RequestConfig,
	method, urlPath string,
	body []byte,
) (*http.Request, error) {
	cfg.Method = method
	cfg.Body = string(body)
	req, err := web.NewHTTPRequestWithPath(ctx, cfg, urlPath)
	if err != nil {
		return nil, fmt.Errorf("create HTTP request: %w", err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *Client) do(req *http.Request, parse func(body io.Reader) error) error {
	return web.DoHTTP(c.httpClient).OnNokCode(readStatusError).Request(req, parse)
}
