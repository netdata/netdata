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
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type probeResult struct {
	status         string
	responseTime   int64
	responseLength int
}

func (c *Collector) prepareRequest(ctx context.Context) (*http.Request, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		// url.Error includes the full URL, which may contain credentials.
		if urlErr, ok := errors.AsType[*url.Error](err); ok {
			err = urlErr.Err
		}
		return nil, fmt.Errorf("creating HTTP request: %w", err)
	}

	if err := c.readCookieFile(ctx); err != nil {
		return nil, fmt.Errorf("error on reading cookie file '%s': %v", c.CookieFile, err)
	}
	return req, nil
}

func (c *Collector) probe(ctx context.Context) (probeResult, error) {
	req, err := c.prepareRequest(ctx)
	if err != nil {
		return probeResult{}, err
	}

	start := time.Now()
	resp, err := c.httpClient.Do(req)
	elapsed := time.Since(start)

	// A blocked redirect can itself be the expected response.
	acceptedRedirect := errors.Is(err, web.ErrRedirectAttempted) && resp != nil && c.acceptedStatuses[resp.StatusCode]
	var result probeResult
	if err == nil || acceptedRedirect {
		result.responseTime = elapsed.Milliseconds()
		result.status, result.responseLength = c.checkResponse(resp)
	} else {
		result.status = requestErrorStatus(err)
		c.Debugf("HTTP request failed: %s", result.status)
	}
	web.CloseBody(resp)
	return result, ctx.Err()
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

func (c *Collector) checkResponse(resp *http.Response) (status string, length int) {
	c.Debugf("received HTTP status %d", resp.StatusCode)
	if !c.acceptedStatuses[resp.StatusCode] {
		return statusBadStatus, 0
	}

	body, err := io.ReadAll(resp.Body)
	// net/http closes the body when the redirect policy stops a request.
	if err != nil && !errors.Is(err, io.EOF) && !strings.Contains(err.Error(), "read on closed response body") {
		c.Limit("httpcheck:read-body", 1, time.Hour).Warningf("error on reading body : %v", err)
		return statusBadContent, 0
	}

	if c.reResponse != nil && !c.reResponse.Match(body) {
		return statusBadContent, len(body)
	}
	if !c.checkHeader(resp) {
		return statusBadHeader, len(body)
	}
	return statusSuccess, len(body)
}

func (c *Collector) checkHeader(resp *http.Response) bool {
	for _, m := range c.headerMatch {
		value := resp.Header.Get(m.key)

		var ok bool
		switch {
		case value == "":
			ok = m.exclude
		case m.valMatcher == nil:
			ok = !m.exclude
		default:
			ok = m.valMatcher.MatchString(value)
		}

		if !ok {
			c.Debugf("header check failed for %q (exclude=%v)", m.key, m.exclude)
			return false
		}
	}

	return true
}

func (c *Collector) readCookieFile(ctx context.Context) error {
	if c.CookieFile == "" {
		return nil
	}

	modTime, err := c.statCookieFile(ctx, c.CookieFile)
	if err != nil {
		return err
	}

	if c.cookieFileModTime.Equal(modTime) {
		c.Debugf("cookie file '%s' modification time has not changed, using previously read data", c.CookieFile)
		return nil
	}

	c.Debugf("reading cookie file '%s'", c.CookieFile)

	jar, err := loadCookieJar(ctx, c.CookieFile, c.openCookieFile)
	if err != nil {
		return err
	}

	c.httpClient.Jar = jar
	c.cookieFileModTime = modTime

	return nil
}
