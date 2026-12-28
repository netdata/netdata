// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// urlPathStatus is the JSON status page, which Icecast has since version 2.4.0.
const urlPathStatus = "/status-json.xsl"

var (
	errNotIcecast     = errors.New("the response is not an Icecast status page")
	errNoSources      = errors.New("Icecast reports no sources")
	errNoNamedSources = errors.New("Icecast reports no source with a name")
)

// fetchSources requests the sources from the status page. It returns an error when there are none.
func (c *Collector) fetchSources(ctx context.Context) ([]sourceStats, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStatus)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	var status statusResponse
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &status); err != nil {
		return nil, err
	}
	if status.IceStats == nil {
		return nil, publicError(errNotIcecast)
	}
	if len(status.IceStats.Sources) == 0 {
		return nil, publicError(errNoSources)
	}
	return status.IceStats.Sources, nil
}

// publicError keeps the message of an error visible for jobs that use secret references.
func publicError(err error) error { return dyncfg.NewPublicError(err.Error(), err) }
