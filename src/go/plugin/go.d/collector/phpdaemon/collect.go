// SPDX-License-Identifier: GPL-3.0-or-later

package phpdaemon

import (
	"context"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type fullStatus struct {
	Alive       int64  `json:"alive"`
	Shutdown    int64  `json:"shutdown"`
	Idle        int64  `json:"idle"`
	Busy        int64  `json:"busy"`
	Reloading   int64  `json:"reloading"`
	Preinit     int64  `json:"preinit"`
	Init        int64  `json:"init"`
	Initialized int64  `json:"initialized"`
	Uptime      *int64 `json:"uptime"`
}

func (c *Collector) fetchFullStatus(ctx context.Context) (*fullStatus, error) {
	req, err := web.NewHTTPRequest(ctx, c.RequestConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP request: %w", err)
	}

	var st fullStatus
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &st); err != nil {
		return nil, err
	}

	// The first successful FullStatus response decides whether this job charts uptime.
	c.detectUptime.Do(func() { c.hasUptime = st.Uptime != nil })

	// Daemon::getStateOfWorkers includes workers still starting up in the idle count.
	st.Initialized = st.Idle - st.Init - st.Preinit
	return &st, nil
}
