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

// An unverifiable target is unavailable. Preserve the shared cancellation and timeout responses.
func (t functionTimeout) verificationError(ctx context.Context, err error, format string, args ...any) *funcapi.FunctionResponse {
	resp := t.queryError(ctx, err, format, args...)
	if resp.Status == 500 {
		resp.Status = 503
	}
	return resp
}

// A transaction pooler may acquire the real backend only when it receives BEGIN.
func (t functionTimeout) targetAcquisitionError(ctx context.Context, err error, database, operation string) *funcapi.FunctionResponse {
	cause := err
	var connectErr *pgconn.ConnectError
	if errors.As(err, &connectErr) {
		// pgx joins failed endpoint attempts in order. Classify the last and keep the full diagnostic.
		var attempts interface{ Unwrap() []error }
		if errors.As(connectErr.Unwrap(), &attempts) {
			if all := attempts.Unwrap(); len(all) > 0 {
				cause = all[len(all)-1]
			}
		}
	}
	if resp := t.interruption(ctx, cause); resp != nil {
		return resp
	}
	var pgErr *pgconn.PgError
	if errors.As(cause, &pgErr) && pgErr.Code == sqlStateTooManyConnections {
		return funcapi.ErrorResponse(503, "the server refused a connection to database %q because of a "+
			"connection limit; a query plan needs one connection besides the metrics connection", database)
	}
	return funcapi.InternalErrorResponse("%s %q: %v", operation, database, err)
}

// SQLSTATE codes of a query that names a view or column that no longer exists.
const (
	sqlStateUndefinedTable  = "42P01"
	sqlStateUndefinedColumn = "42703"
)

// SQLSTATE codes a plan request maps to its own statuses.
const (
	sqlStateTooManyConnections = "53300"
	sqlStateLockNotAvailable   = "55P03"
	sqlStateUnknownDatabase    = "3D000"
)
