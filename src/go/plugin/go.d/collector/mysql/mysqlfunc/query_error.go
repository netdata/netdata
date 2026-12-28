// SPDX-License-Identifier: GPL-3.0-or-later

package mysqlfunc

import (
	"context"
	"errors"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// isTimeout reports whether a query failed because the deadline of ctx passed, whatever error the driver returns. The
// request reaches a handler only as a cancellation, so a deadline is always a timeout that the Function has set.
func isTimeout(ctx context.Context, err error) bool {
	return err != nil &&
		(errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded))
}

// queryErrorResponse answers 504 for a query that timed out, and status with the error for any other failure.
func queryErrorResponse(ctx context.Context, err error, status int, msg string) *funcapi.FunctionResponse {
	if isTimeout(ctx, err) {
		return funcapi.ErrorResponse(504, "query timed out")
	}
	return funcapi.ErrorResponse(status, "%s: %v", msg, err)
}
