// SPDX-License-Identifier: GPL-3.0-or-later

// Package client reads the health of a vCenter Server Appliance from its vSphere REST API.
//
// A login with the name and password of a vSphere user creates a session. The other requests send the session ID in a
// header. The appliance ends a session at logout, or when nobody uses it for some time.
//
// The states of the components: https://developer.broadcom.com/xapis/vsphere-automation-api/latest/appliance/health/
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
	urlPathSession = "/rest/com/vmware/cis/session"
	urlPathHealth  = "/rest/appliance/health/"

	sessionIDHeader = "vmware-api-session-id"
)

// Component is a part of the appliance, as the health API names it in its paths.
type Component string

const (
	System              Component = "system" // the appliance as a whole
	ApplianceManagement Component = "applmgmt"
	Load                Component = "load"
	Memory              Component = "mem"
	Swap                Component = "swap"
	DatabaseStorage     Component = "database-storage"
	Storage             Component = "storage"
	SoftwarePackages    Component = "software-packages" // available software updates
)

func New(ctx context.Context, clientConfig web.ClientConfig, requestConfig web.RequestConfig) (*Client, error) {
	httpClient, err := newHTTPClient(ctx, clientConfig)
	if err != nil {
		return nil, err
	}
	return &Client{
		httpClient: httpClient,
		username:   requestConfig.Username,
		password:   requestConfig.Password,
		// The API defines the method, the body and the authentication of each request.
		request: web.RequestConfig{
			URL:     requestConfig.URL,
			Headers: requestConfig.Headers,
		},
	}, nil
}

// Client is a session with one appliance. Calls to Health can run in parallel, but not together with other calls.
type Client struct {
	httpClient *http.Client
	request    web.RequestConfig
	username   string
	password   string
	sessionID  string
}

// EnsureSession logs in if the client has no session, or if the appliance ended it.
func (c *Client) EnsureSession(ctx context.Context) error {
	if c.sessionID != "" {
		err := c.checkSession(ctx)
		if err == nil {
			return nil
		}
		if !hasStatus(err, http.StatusUnauthorized) {
			return fmt.Errorf("check session: %w", err)
		}
		c.sessionID = ""
	}

	sessionID, err := c.createSession(ctx)
	if err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	c.sessionID = sessionID
	return nil
}

// Health returns the state of a component, for example "green".
func (c *Client) Health(ctx context.Context, component Component) (string, error) {
	req, err := c.newRequest(ctx, http.MethodGet, urlPathHealth+string(component))
	if err != nil {
		return "", err
	}

	var health struct {
		State string `json:"value"`
	}
	err = c.do(req, func(body io.Reader) error {
		return json.NewDecoder(body).Decode(&health)
	})
	return health.State, explainHealthError(err)
}

// Close ends the session and closes the connections to the appliance, even if it returns an error.
func (c *Client) Close(ctx context.Context) error {
	defer c.httpClient.CloseIdleConnections()

	if c.sessionID == "" {
		return nil
	}
	err := c.deleteSession(ctx)
	c.sessionID = ""
	if err != nil {
		return fmt.Errorf("log out: %w", err)
	}
	return nil
}

func (c *Client) createSession(ctx context.Context) (string, error) {
	req, err := c.newRequest(ctx, http.MethodPost, urlPathSession)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(c.username, c.password)

	var sessionID string
	err = c.do(req, func(body io.Reader) error {
		sessionID, err = decodeSessionID(body)
		return err
	})
	return sessionID, explainLoginError(err)
}

func (c *Client) checkSession(ctx context.Context) error {
	req, err := c.newRequest(ctx, http.MethodPost, urlPathSession)
	if err != nil {
		return err
	}
	req.URL.RawQuery = "~action=get"
	return c.do(req, nil)
}

func (c *Client) deleteSession(ctx context.Context) error {
	req, err := c.newRequest(ctx, http.MethodDelete, urlPathSession)
	if err != nil {
		return err
	}
	return c.do(req, nil)
}

func (c *Client) newRequest(ctx context.Context, method, urlPath string) (*http.Request, error) {
	cfg := c.request
	cfg.Method = method
	req, err := web.NewHTTPRequestWithPath(ctx, cfg, urlPath)
	if err != nil {
		return nil, fmt.Errorf("create HTTP request: %w", err)
	}
	if c.sessionID != "" {
		req.Header.Set(sessionIDHeader, c.sessionID)
	}
	return req, nil
}

func (c *Client) do(req *http.Request, parse func(body io.Reader) error) error {
	return web.DoHTTP(c.httpClient).OnNokCode(readStatusError).Request(req, parse)
}

// maxIdleConns is enough to keep the connections of one Health call for each component. With the default of two, every
// poll would open new ones.
const maxIdleConns = 8

func newHTTPClient(ctx context.Context, cfg web.ClientConfig) (*http.Client, error) {
	if cfg.ForceHTTP2 {
		return web.NewHTTPClient(ctx, cfg) // sends parallel requests over one connection
	}
	transport, err := web.NewHTTPTransport(ctx, cfg)
	if err != nil {
		return nil, err
	}
	transport.MaxIdleConnsPerHost = maxIdleConns
	return web.NewHTTPClientWithTransport(cfg, transport), nil
}
