// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/pgdsn"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/sqlpool"
)

var errSQLDSNNotSet = errors.New("SQL DSN is not set")

// Deps provides the job settings needed by the two query methods.
type Deps interface {
	Connection() (dsn string, timeout time.Duration)
	TopQueries() QueryConfig
	RunningQueries() QueryConfig
}

type QueryConfig struct {
	Disabled bool
	Limit    int
	Timeout  time.Duration
}

// funcRouter routes method calls to appropriate function handlers.
// Owns shared SQL connection used by all function handlers.
type funcRouter struct {
	deps Deps

	handlers map[string]funcapi.MethodHandler

	// Shared SQL connection
	db   *sql.DB
	dbMu sync.Mutex

	// Column detection cache for pg_stat_statements
	pgStatStatementsColumns   map[string]bool
	pgStatStatementsColumnsMu sync.RWMutex
}

func New(deps Deps) funcapi.MethodHandler {
	r := &funcRouter{
		deps:     deps,
		handlers: make(map[string]funcapi.MethodHandler),
	}
	r.handlers[topQueriesMethodID] = newFuncTopQueries(r)
	r.handlers[runningQueriesMethodID] = newFuncRunningQueries(r)
	return r
}

// Compile-time interface check.
var _ funcapi.MethodHandler = (*funcRouter)(nil)

func (r *funcRouter) MethodParams(ctx context.Context, method string) ([]funcapi.ParamConfig, error) {
	if h, ok := r.handlers[method]; ok {
		return h.MethodParams(ctx, method)
	}
	return nil, fmt.Errorf("unknown method: %s", method)
}

func (r *funcRouter) Handle(
	ctx context.Context,
	method string,
	params funcapi.ResolvedParams,
) *funcapi.FunctionResponse {
	if h, ok := r.handlers[method]; ok {
		return h.Handle(ctx, method, params)
	}
	return funcapi.NotFoundResponse(method)
}

func (r *funcRouter) Cleanup(ctx context.Context) {
	for _, h := range r.handlers {
		h.Cleanup(ctx)
	}
	r.dbMu.Lock()
	defer r.dbMu.Unlock()
	if r.db != nil {
		_ = r.db.Close()
		r.db = nil
	}
}

// ensureDB lazily initializes the SQL connection.
func (r *funcRouter) ensureDB(ctx context.Context) error {
	r.dbMu.Lock()
	defer r.dbMu.Unlock()

	if r.db != nil {
		return nil
	}
	dsn, timeout := r.deps.Connection()
	if dsn == "" {
		return errSQLDSNNotSet
	}

	connector, err := pgdsn.OpenConnector(dsn)
	if err != nil {
		return fmt.Errorf("error opening SQL connection: %w", err)
	}

	db := sqlpool.OpenSingle(connector, timeout)

	pingCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		_ = db.Close()
		return fmt.Errorf("error pinging SQL connection: %w", err)
	}

	r.db = db
	return nil
}

func Methods() []funcapi.FunctionConfig {
	return []funcapi.FunctionConfig{
		topQueriesFunctionConfig(),
		runningQueriesFunctionConfig(),
	}
}
