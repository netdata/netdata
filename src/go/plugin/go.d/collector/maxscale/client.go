// SPDX-License-Identifier: GPL-3.0-or-later

package maxscale

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// Resources of the MaxScale REST API (https://mariadb.com/docs/maxscale/reference/maxscale-rest-api).
const (
	urlPathMaxScale = "/maxscale"
	urlPathThreads  = "/maxscale/threads"
	urlPathServers  = "/servers"
)

var errNotMaxScale = publicError("the response is not from the MaxScale REST API")

// snapshot is what MaxScale reports in one collection.
type snapshot struct {
	uptime  int64
	threads []thread
	servers []server
}

func (c *Collector) fetchSnapshot(ctx context.Context) (*snapshot, error) {
	var (
		maxscale maxscaleResponse
		threads  threadsResponse
		servers  serversResponse
	)

	if err := c.fetch(ctx, urlPathMaxScale, &maxscale); err != nil {
		return nil, err
	}
	if maxscale.Data == nil {
		return nil, errNotMaxScale
	}
	if err := c.fetch(ctx, urlPathThreads, &threads); err != nil {
		return nil, err
	}
	if err := c.fetch(ctx, urlPathServers, &servers); err != nil {
		return nil, err
	}

	return &snapshot{
		uptime:  maxscale.Data.Attributes.Uptime,
		threads: threads.Data,
		servers: servers.Data,
	}, nil
}

func (c *Collector) fetch(ctx context.Context, urlPath string, response any) error {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPath)
	if err != nil {
		return fmt.Errorf("create %s request: %w", urlPath, err)
	}
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, response); err != nil {
		return explainStatusCode(err)
	}
	return nil
}

// publicError returns an error whose message stays visible for jobs that use secret references.
func publicError(message string) error { return dyncfg.NewPublicError(message, errors.New(message)) }

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized):
		// MaxScale gives the same answer to a client whose address it does not allow, even when the password is right.
		message = "MaxScale denied access; check the username and password, and the addresses that its REST API allows"
	case web.IsStatusCode(err, http.StatusNotFound):
		message = "MaxScale REST API not found; check that the URL is correct"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
