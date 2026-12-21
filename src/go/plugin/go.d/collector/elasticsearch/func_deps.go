// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearch

import (
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
)

func functionHandler(job collectorapi.RuntimeJob) funcapi.MethodHandler {
	c, ok := job.Collector().(*Collector)
	if !ok {
		return nil
	}
	return c.handler
}

type functionDeps struct{ c *Collector }

func (d functionDeps) TopQueriesEnabled() bool          { return !d.c.Functions.TopQueries.Disabled }
func (d functionDeps) TopQueriesLimit() int             { return d.c.topQueriesLimit() }
func (d functionDeps) TopQueriesTimeout() time.Duration { return d.c.topQueriesTimeout() }
func (d functionDeps) HTTPClient() *http.Client         { return d.c.httpClient }
func (d functionDeps) RequestConfig() web.RequestConfig { return d.c.RequestConfig }
