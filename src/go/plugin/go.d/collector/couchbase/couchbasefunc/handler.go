// SPDX-License-Identifier: GPL-3.0-or-later

package couchbasefunc

import (
	"net/http"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

// Deps uses the HTTP client owned by the job.
type Deps interface {
	RequestJSON(*http.Request, any) error
}

type Config struct {
	Request  web.RequestConfig
	QueryURL string
	Disabled bool
	Timeout  time.Duration
	Limit    int
}

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{topQueriesFunctionConfig()}
}

func New(deps Deps, cfg Config) funcapi.MethodHandler {
	return &funcTopQueries{
		deps: deps,
		cfg:  cfg,
	}
}
