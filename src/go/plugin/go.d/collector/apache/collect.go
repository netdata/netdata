// SPDX-License-Identifier: GPL-3.0-or-later

package apache

import (
	"context"
	"fmt"
	"io"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// optionalCharts are the charts that depend on the configuration of Apache.
type optionalCharts struct {
	connections      bool // reported by an asynchronous MPM, such as event
	asyncConnections bool // reported by an asynchronous MPM, such as event
	extendedStatus   bool // reported with ExtendedStatus On
}

// collect returns the current report of the server. The first valid report, which is usually the one of Check, decides
// which optional charts the job has until it stops.
func (c *Collector) collect(ctx context.Context) (*serverStatus, error) {
	status, err := c.requestServerStatus(ctx)
	if err != nil {
		return nil, err
	}
	if status.isEmpty() {
		return nil, fmt.Errorf("no Apache status in the response from '%s':"+
			" check that 'url' is the mod_status page and ends with '?auto'", c.RedactedURL())
	}

	if c.optionalCharts == nil {
		c.optionalCharts = &optionalCharts{
			connections:      status.connections != nil,
			asyncConnections: status.keepAliveConnections != nil,
			extendedStatus:   status.totalAccesses != nil,
		}
	}

	return status, nil
}

func (c *Collector) requestServerStatus(ctx context.Context) (*serverStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, err
	}

	var status *serverStatus
	err = web.DoHTTP(c.httpClient).Request(req, func(body io.Reader) (err error) {
		status, err = parseServerStatus(body)
		return err
	})
	if err != nil {
		return nil, err
	}

	return status, nil
}
