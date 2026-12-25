// SPDX-License-Identifier: GPL-3.0-or-later

package phpdaemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

var errNotFullStatus = errors.New("the response has no 'idle' or 'busy' workers, so it is not a phpDaemon status")

// fullStatus is the reply of the FullStatus application, which the user adds to phpDaemon as metadata.yaml shows:
// the result of Daemon::getStateOfWorkers and the uptime of the daemon.
//
// Two of its values are not used: "alive" counts a worker twice while a graceful restart replaces it, and "reloading"
// is always zero, because only the master process of phpDaemon counts it.
type fullStatus struct {
	Shutdown int64  `json:"shutdown"`
	Idle     *int64 `json:"idle"` // Includes the workers in Preinit and Init.
	Busy     *int64 `json:"busy"`
	Preinit  int64  `json:"preinit"`
	Init     int64  `json:"init"`
	Uptime   *int64 `json:"uptime"`
}

func (c *Collector) fetchFullStatus(ctx context.Context) (*fullStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("create status request: %w", err)
	}

	var status fullStatus
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &status); err != nil {
		return nil, err
	}
	if status.Idle == nil || status.Busy == nil {
		return nil, errNotFullStatus
	}

	// The first successful response decides whether this job has an uptime chart.
	c.detectUptime.Do(func() { c.hasUptime = status.Uptime != nil })

	return &status, nil
}
