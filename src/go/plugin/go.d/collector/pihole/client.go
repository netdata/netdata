// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

const (
	urlPathAuth    = "/api/auth"
	urlPathSummary = "/api/stats/summary"

	sessionIDHeader = "X-FTL-SID"

	// logoutTimeout limits how long a job that stops waits for Pi-hole.
	logoutTimeout = 2 * time.Second
)

const notPiholeMessage = "the response is not from the Pi-hole v6 API; check 'url' and the Pi-hole version"

var errNotPihole = dyncfg.NewPublicError(notPiholeMessage, errors.New(notPiholeMessage))

// apiClient reads the statistics of one Pi-hole from its API (https://ftl.pi-hole.net/master/docs/).
//
// A login with the password creates a session. The other requests send the session ID in a header. Pi-hole ends a session
// at logout, or when nobody uses it for some time.
type apiClient struct {
	httpClient *http.Client
	request    web.RequestConfig
	sessionID  string // empty if there is no session; a Pi-hole without a password never creates one
}

func newAPIClient(ctx context.Context, cfg web.HTTPConfig) (*apiClient, error) {
	httpClient, err := web.NewHTTPClient(ctx, cfg.ClientConfig)
	if err != nil {
		return nil, err
	}
	return &apiClient{
		httpClient: httpClient,
		request:    cfg.RequestConfig,
	}, nil
}

func (c *apiClient) fetchSummary(ctx context.Context) (*summaryResponse, error) {
	if err := c.ensureSession(ctx); err != nil {
		return nil, err
	}

	var summary summaryResponse
	if err := c.do(ctx, http.MethodGet, urlPathSummary, "", &summary); err != nil {
		return nil, fmt.Errorf("get statistics: %w", err)
	}
	if summary.Took == nil {
		return nil, errNotPihole
	}
	return &summary, nil
}

// ensureSession logs in if there is no session, or if Pi-hole ended it.
func (c *apiClient) ensureSession(ctx context.Context) error {
	if c.sessionID != "" {
		err := c.do(ctx, http.MethodGet, urlPathAuth, "", nil)
		if err == nil {
			return nil
		}
		if !hasStatus(err, http.StatusUnauthorized) {
			return fmt.Errorf("check session: %w", err)
		}
		c.sessionID = ""
	}

	sessionID, err := c.login(ctx)
	if err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	c.sessionID = sessionID
	return nil
}

func (c *apiClient) login(ctx context.Context) (string, error) {
	body, err := json.Marshal(map[string]string{"password": c.request.Password})
	if err != nil {
		return "", err
	}

	var auth authResponse
	if err := c.do(ctx, http.MethodPost, urlPathAuth, string(body), &auth); err != nil {
		return "", explainLoginError(err)
	}
	if !auth.Session.Valid {
		return "", errNotPihole
	}
	return auth.Session.ID, nil
}

// close logs out and closes the connections to Pi-hole, even if it returns an error. Pi-hole allows a limited number of
// sessions, 16 by default. Without a logout, the session would occupy one of them until it times out.
func (c *apiClient) close(ctx context.Context) error {
	defer c.httpClient.CloseIdleConnections()

	if c.sessionID == "" {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, logoutTimeout)
	defer cancel()

	err := c.do(ctx, http.MethodDelete, urlPathAuth, "", nil)
	c.sessionID = ""
	if err != nil && !hasStatus(err, http.StatusUnauthorized) { // 401: Pi-hole already ended the session
		return fmt.Errorf("log out: %w", err)
	}
	return nil
}

// do sends a request in the current session, if there is one, and decodes the reply into dst, unless dst is nil.
func (c *apiClient) do(ctx context.Context, method, urlPath, body string, dst any) error {
	cfg := c.request
	cfg.Method = method
	cfg.Body = body
	req, err := web.NewHTTPRequestWithPath(ctx, cfg, urlPath)
	if err != nil {
		return fmt.Errorf("create HTTP request: %w", err)
	}
	if c.sessionID != "" {
		req.Header.Set(sessionIDHeader, c.sessionID)
	}

	client := web.DoHTTP(c.httpClient).OnNokCode(checkStatus)
	if dst == nil {
		return client.Request(req, nil)
	}
	return client.RequestJSON(req, dst)
}

// statusError is the reason for an unsuccessful response. web.Client adds the status code to the message.
type statusError struct {
	code   int
	method string // of the last request; after a redirect, a POST can become a GET without the body
	reason string
}

func (e *statusError) Error() string { return e.reason }

func hasStatus(err error, code int) bool {
	statusErr, ok := errors.AsType[*statusError](err)
	return ok && statusErr.code == code
}

func lostPasswordInRedirect(err error) bool {
	statusErr, ok := errors.AsType[*statusError](err)
	return ok && statusErr.method != http.MethodPost
}

func checkStatus(resp *http.Response) (bool, error) {
	if resp.StatusCode == http.StatusNoContent { // the reply to a logout
		return true, nil
	}

	var body errorResponse
	_ = json.NewDecoder(resp.Body).Decode(&body) // a proxy can answer with something else
	return false, &statusError{
		code:   resp.StatusCode,
		method: resp.Request.Method,
		reason: cmp.Or(body.Error.Message, body.Session.Message, http.StatusText(resp.StatusCode)),
	}
}

// explainLoginError adds a public message to the errors with a known cause. A job that uses secret references logs only
// this message; other jobs also log the request and the reason that Pi-hole gives.
func explainLoginError(err error) error {
	var message string
	switch {
	case lostPasswordInRedirect(err):
		message = "a redirect dropped the password from the login request; set 'url' to the address that it leads to"
	case hasStatus(err, http.StatusUnauthorized):
		message = "Pi-hole rejected the login; check the password"
	case hasStatus(err, http.StatusBadRequest): // the web interface is at /admin, but the API is not
		message = "Pi-hole did not accept the login request; set an app password if it uses two-factor authentication, " +
			"and leave '/admin' out of 'url'"
	case hasStatus(err, http.StatusTooManyRequests):
		message = "Pi-hole accepts no login for now: it has too many sessions or login attempts"
	case hasStatus(err, http.StatusNotFound), isNotJSON(err):
		message = notPiholeMessage
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}

func isNotJSON(err error) bool {
	_, ok := errors.AsType[*json.SyntaxError](err)
	return ok
}
