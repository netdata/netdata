// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// urlPathCounters is the counters report of the Squid cache manager, which Squid serves over HTTP since version 3.2
// (https://wiki.squid-cache.org/Features/CacheManager/Index).
const urlPathCounters = "/squid-internal-mgr/counters"

var errNoCounters = errors.New("the response has no Squid counters")

func (c *Collector) newHTTPClient(ctx context.Context) (*http.Client, error) {
	cfg := c.ClientConfig
	if c.authenticatesToSquid() {
		// fetchCounters sends the credentials to Squid. The client would send them to a proxy.
		cfg.ProxyUsername, cfg.ProxyPassword = "", ""
	}
	return web.NewHTTPClient(ctx, cfg)
}

// authenticatesToSquid reports whether the proxy credentials are for the monitored Squid. Squid is a proxy itself, so an
// access rule that requires proxy authentication covers its cache manager too. With a proxy URL, the credentials are for
// the proxy in front of Squid.
func (c *Collector) authenticatesToSquid() bool {
	return c.ProxyURL == "" && c.ProxyUsername != "" && c.ProxyPassword != ""
}

// fetchCounters requests the counters report and returns the charted counters in it. It returns an error when there are
// none.
func (c *Collector) fetchCounters(ctx context.Context) (counterValues, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathCounters)
	if err != nil {
		return nil, fmt.Errorf("create counters request: %w", err)
	}
	if c.authenticatesToSquid() && req.Header.Get("Proxy-Authorization") == "" {
		credentials := base64.StdEncoding.EncodeToString([]byte(c.ProxyUsername + ":" + c.ProxyPassword))
		req.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}

	var counters counterValues
	err = web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) (err error) {
		counters, err = c.parseCounters(body)
		return err
	})
	if err != nil {
		return nil, explainStatusCode(err)
	}
	if len(counters) == 0 {
		return nil, dyncfg.NewPublicError(errNoCounters.Error(), errNoCounters)
	}
	return counters, nil
}

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		message = "the cache manager password of Squid is missing or wrong (HTTP 401 Unauthorized)"
	case web.IsStatusCode(err, http.StatusForbidden):
		message = "the access rules of Squid deny Netdata access to the cache manager (HTTP 403 Forbidden)"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "the server does not provide the Squid counters at the configured URL (HTTP 404 Not Found)"
	case web.IsStatusCode(err, http.StatusProxyAuthRequired):
		message = "the proxy login is missing or wrong (HTTP 407 Proxy Authentication Required)"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
