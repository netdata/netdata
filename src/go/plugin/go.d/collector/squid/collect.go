// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	// https://wiki.squid-cache.org/Features/CacheManager/Index#controlling-access-to-the-cache-manager
	urlPathServerStats = "/squid-internal-mgr/counters"
)

var statsCounters = map[string]bool{
	"client_http.kbytes_in":      true,
	"client_http.kbytes_out":     true,
	"server.all.errors":          true,
	"server.all.requests":        true,
	"server.all.kbytes_out":      true,
	"server.all.kbytes_in":       true,
	"client_http.errors":         true,
	"client_http.hits":           true,
	"client_http.requests":       true,
	"client_http.hit_kbytes_out": true,
}

func (c *Collector) collect(ctx context.Context) (map[string]int64, error) {
	mx := make(map[string]int64)

	if err := c.collectCounters(ctx, mx); err != nil {
		return nil, err
	}

	return mx, nil
}

// authenticatesToSquid reports whether the proxy credentials are for the monitored Squid. Squid is a proxy itself, so an
// access rule that requires proxy authentication covers its manager pages too. With a proxy URL, the credentials are for
// the proxy in front of Squid.
func (c *Collector) authenticatesToSquid() bool {
	return c.ProxyURL == "" && c.ProxyUsername != "" && c.ProxyPassword != ""
}

func (c *Collector) collectCounters(ctx context.Context, mx map[string]int64) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathServerStats)
	if err != nil {
		return fmt.Errorf("failed to create '%s' request: %w", urlPathServerStats, err)
	}
	if c.authenticatesToSquid() && req.Header.Get("Proxy-Authorization") == "" {
		credentials := base64.StdEncoding.EncodeToString([]byte(c.ProxyUsername + ":" + c.ProxyPassword))
		req.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}

	return web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) error {
		sc := bufio.NewScanner(body)

		for sc.Scan() {
			key, value, ok := strings.Cut(sc.Text(), "=")
			if !ok {
				continue
			}

			key, value = strings.TrimSpace(key), strings.TrimSpace(value)

			if !statsCounters[key] {
				continue
			}

			v, err := strconv.ParseInt(value, 10, 64)
			if err != nil {
				c.Debugf("failed to parse key %s value %s: %v", key, value, err)
				continue
			}

			mx[key] = v
		}

		if len(mx) == 0 {
			return fmt.Errorf("unexpected response from '%s': no metrics found", req.URL.Redacted())
		}
		return nil
	})
}
