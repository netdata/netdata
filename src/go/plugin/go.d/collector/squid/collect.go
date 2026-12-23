// SPDX-License-Identifier: GPL-3.0-or-later

package squid

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

const (
	// https://wiki.squid-cache.org/Features/CacheManager/Index#controlling-access-to-the-cache-manager
	urlPathServerStats = "/squid-internal-mgr/counters"
)

// authenticatesToSquid reports whether the proxy credentials are for the monitored Squid. Squid is a proxy itself, so an
// access rule that requires proxy authentication covers its manager pages too. With a proxy URL, the credentials are for
// the proxy in front of Squid.
func (c *Collector) authenticatesToSquid() bool {
	return c.ProxyURL == "" && c.ProxyUsername != "" && c.ProxyPassword != ""
}

func (c *Collector) collectCounters(ctx context.Context) (map[string]metrix.SampleValue, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathServerStats)
	if err != nil {
		return nil, fmt.Errorf("failed to create '%s' request: %w", urlPathServerStats, err)
	}
	if c.authenticatesToSquid() && req.Header.Get("Proxy-Authorization") == "" {
		credentials := base64.StdEncoding.EncodeToString([]byte(c.ProxyUsername + ":" + c.ProxyPassword))
		req.Header.Set("Proxy-Authorization", "Basic "+credentials)
	}

	values := newCounterValues()
	err = web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) error {
		var found bool
		sc := bufio.NewScanner(body)
		for sc.Scan() {
			key, value, ok := bytes.Cut(sc.Bytes(), []byte("="))
			if !ok {
				continue
			}
			key = bytes.TrimSpace(key)
			if _, ok := values[string(key)]; !ok {
				continue
			}

			v, err := strconv.ParseInt(string(bytes.TrimSpace(value)), 10, 64)
			if err != nil {
				c.Debugf("ignoring invalid counter %s", key)
				continue
			}
			values[string(key)] = float64(v)
			found = true
		}
		if err := sc.Err(); err != nil {
			return fmt.Errorf("reading Squid counters: %w", err)
		}
		if !found {
			return errors.New("no metrics found")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return values, ctx.Err()
}
