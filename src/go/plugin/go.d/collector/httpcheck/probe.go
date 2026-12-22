// SPDX-License-Identifier: GPL-3.0-or-later

package httpcheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// probeResult is the outcome of one request.
type probeResult struct {
	status         string
	responseTime   time.Duration // until the response headers arrived
	responseLength int           // bytes of a fully read body
}

// probe sends the configured request and checks the response. It fails only when the request
// cannot be prepared or the context is canceled.
func (c *Collector) probe(ctx context.Context) (probeResult, error) {
	req, err := c.prepareRequest(ctx)
	if err != nil {
		return probeResult{}, err
	}

	start := time.Now()
	resp, err := c.httpClient.Do(req)
	elapsed := time.Since(start)
	defer web.CloseBody(resp)

	if c.isAcceptedRedirect(resp, err) {
		// net/http has already closed the body.
		resp.Body, err = http.NoBody, nil
	}

	var result probeResult
	if err != nil {
		c.Debugf("HTTP request failed: %v", withoutURL(err))
		result.status = requestErrorStatus(err)
	} else {
		result.responseTime = elapsed
		result.status, result.responseLength = c.checkResponse(resp)
	}

	return result, ctx.Err()
}

func (c *Collector) prepareRequest(ctx context.Context) (*http.Request, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("create HTTP request: %w", withoutURL(err))
	}

	if err := c.refreshCookies(ctx); err != nil {
		return nil, fmt.Errorf("read cookie file: %w", err)
	}

	return req, nil
}

// isAcceptedRedirect reports whether a redirect that the client refused to follow is the expected
// response. Such a request returns both a response and an error.
func (c *Collector) isAcceptedRedirect(resp *http.Response, err error) bool {
	return errors.Is(err, web.ErrRedirectAttempted) && resp != nil &&
		slices.Contains(c.AcceptedStatuses, resp.StatusCode)
}

// withoutURL drops the request URL that net/http adds to its errors, because it may contain
// credentials.
func withoutURL(err error) error {
	if urlErr, ok := errors.AsType[*url.Error](err); ok {
		return urlErr.Err
	}
	return err
}

func requestErrorStatus(err error) string {
	if errors.Is(err, web.ErrRedirectAttempted) {
		return statusRedirect
	}
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return statusTimeout
	}
	return statusNoConnection
}

// checkResponse stops at the first failed check: status code, body, then headers.
func (c *Collector) checkResponse(resp *http.Response) (status string, length int) {
	if !slices.Contains(c.AcceptedStatuses, resp.StatusCode) {
		c.Debugf("unexpected HTTP status code %d", resp.StatusCode)
		return statusBadStatus, 0
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		c.Limit("httpcheck:read-body", 1, time.Hour).Warningf("read response body: %v", err)
		return statusBadContent, 0
	}
	if !c.responsePattern.Match(body) {
		c.Debugf("response body (%d bytes) does not match '%s'", len(body), c.responsePattern)
		return statusBadContent, len(body)
	}

	for _, rule := range c.headerRules {
		if !rule.satisfiedBy(resp.Header) {
			c.Debugf("header check failed for '%s' (exclude: %v)", rule.key, rule.exclude)
			return statusBadHeader, len(body)
		}
	}

	return statusSuccess, len(body)
}
