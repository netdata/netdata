// SPDX-License-Identifier: GPL-3.0-or-later

package proxysqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

const (
	topQueriesMethodID = "top-queries"
	topQueriesHelp     = "Top SQL queries from the ProxySQL query digest (stats_mysql_query_digest)"
	paramSort          = "__sort"
)

var errDisabled = errors.New("the top-queries function is disabled in the job configuration")

// Deps is what the Function needs from the collector: the job's connection pool, which the collector owns.
type Deps interface {
	DB() (*sql.DB, error)
}

// Config is the Top Queries configuration of one job, with defaults already applied.
type Config struct {
	Disabled bool
	// Limit is the maximum number of digests a response returns.
	Limit int
	// Timeout bounds one request, column discovery included. Zero keeps the request deadline.
	Timeout time.Duration
}

// Methods returns the Functions of the ProxySQL collector.
func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{{
		ID:             topQueriesMethodID,
		Name:           "Top Queries",
		UpdateEvery:    10,
		Help:           topQueriesHelp,
		RequireCloud:   true,
		RequiredParams: sortParams(),
	}}
}

// New returns the method handler of one job.
func New(deps Deps, cfg Config) funcapi.MethodHandler {
	return &handler{
		deps: deps,
		cfg:  cfg,
	}
}

var _ funcapi.MethodTimeoutHandler = (*handler)(nil)

type handler struct {
	deps Deps
	cfg  Config

	mu sync.Mutex
	// tableColumns are the lowercase column names of stats_mysql_query_digest, read once per job.
	tableColumns map[string]bool
}

// MethodTimeout gives each request one budget, which column discovery and the digest query in Handle share.
func (h *handler) MethodTimeout(method string) time.Duration {
	if method != topQueriesMethodID {
		return 0
	}
	return h.cfg.Timeout
}

// MethodParams offers every sort option without querying ProxySQL, so that query errors reach the caller from Handle.
// A sort column the ProxySQL version lacks falls back to the default, and the response lists the options it has.
func (h *handler) MethodParams(_ context.Context, method string) ([]funcapi.ParamConfig, error) {
	if method != topQueriesMethodID {
		return nil, fmt.Errorf("unknown method: %s", method)
	}
	if h.cfg.Disabled {
		return nil, errDisabled
	}
	return sortParams(), nil
}

func (h *handler) Handle(ctx context.Context, method string, params funcapi.ResolvedParams) *funcapi.FunctionResponse {
	if method != topQueriesMethodID {
		return funcapi.NotFoundResponse(method)
	}
	if h.cfg.Disabled {
		return funcapi.UnavailableResponse(errDisabled.Error())
	}
	db, err := h.deps.DB()
	if err != nil {
		return funcapi.UnavailableResponse(err.Error())
	}
	return h.topQueries(ctx, db, params.Column(paramSort))
}

func (h *handler) Cleanup(context.Context) {}

func sortParams() []funcapi.ParamConfig {
	return []funcapi.ParamConfig{funcapi.BuildSortParam(digestColumns)}
}
