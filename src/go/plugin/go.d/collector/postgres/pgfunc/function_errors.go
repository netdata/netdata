// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// functionTimeout bounds one Function request and names the option that sets it.
type functionTimeout struct {
	option   string
	duration time.Duration
}

// String says what the timeout is and which option sets it.
func (t functionTimeout) String() string {
	return fmt.Sprintf("the Function timeout is %s (%s)", t.duration, t.option)
}

const sqlStateQueryCanceled = "57014"

func (t functionTimeout) queryError(ctx context.Context, err error, format string, args ...any) *funcapi.FunctionResponse {
	if resp := t.interruption(ctx, err); resp != nil {
		return resp
	}
	return funcapi.InternalErrorResponse("%s: %v", fmt.Sprintf(format, args...), err)
}

// The request context takes precedence over the driver's account of an interrupted query.
func (t functionTimeout) interruption(ctx context.Context, err error) *funcapi.FunctionResponse {
	if ctxErr := ctx.Err(); ctxErr != nil {
		err = ctxErr
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return t.timedOut()
	}
	if errors.Is(err, context.Canceled) {
		return funcapi.ErrorResponse(499, "query canceled")
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == sqlStateQueryCanceled {
		return funcapi.ErrorResponse(504, "PostgreSQL canceled the query. %s", pgErr.Message)
	}
	return nil
}

// timedOut is the response to a query stopped by the Function timeout or the request deadline.
func (t functionTimeout) timedOut() *funcapi.FunctionResponse {
	return funcapi.ErrorResponse(504,
		"query timed out: the Function timeout is %s (%s), but the request deadline may be shorter",
		t.duration, t.option)
}

// SQLSTATE codes of a query that names a view or column that no longer exists.
const (
	sqlStateUndefinedTable  = "42P01"
	sqlStateUndefinedColumn = "42703"
)
