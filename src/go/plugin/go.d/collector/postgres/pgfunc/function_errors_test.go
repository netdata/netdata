// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctionTimeout_ContextErrors(t *testing.T) {
	live := context.Background()
	canceled, cancel := context.WithCancel(live)
	cancel()
	expired, stop := context.WithDeadline(live, time.Now().Add(-time.Second))
	defer stop()
	serverErr := &pgconn.PgError{Code: "57014", Message: "canceling statement due to user request"}

	for _, tc := range []struct {
		name    string
		ctx     context.Context
		err     error
		status  int
		message string
	}{
		{"caller canceled, server canceled", canceled, serverErr, 499, "query canceled"},
		{"deadline expired, server canceled", expired, serverErr, 504, "the Function timeout"},
		{"caller canceled, driver timed out", canceled, context.DeadlineExceeded, 499, "query canceled"},
		{"driver canceled", live, context.Canceled, 499, "query canceled"},
		{"driver timed out", live, context.DeadlineExceeded, 504, "the Function timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := (Config{}).runningQueriesTimeout().queryError(tc.ctx, fmt.Errorf("driver: %w", tc.err), "reading rows")
			require.Equal(t, tc.status, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.message)
		})
	}
}
