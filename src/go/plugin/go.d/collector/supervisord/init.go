// SPDX-License-Identifier: GPL-3.0-or-later

package supervisord

import (
	"context"
	"fmt"
	"net/url"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) initClient(ctx context.Context) (*rpcClient, error) {
	u, err := c.parseURL()
	if err != nil {
		return nil, fmt.Errorf("parse 'url': %w", err)
	}
	return newRPCClient(ctx, u, c.ClientConfig)
}

func (c *Collector) parseURL() (*url.URL, error) {
	// A socket path can contain an "@", which web.ParseURL takes for a user name and password that it cannot recognize.
	if u, err := url.Parse(c.URL); err == nil && u.Scheme == "unix" && u.Opaque == "" {
		return u, nil
	}
	return web.ParseURL(c.URL)
}
