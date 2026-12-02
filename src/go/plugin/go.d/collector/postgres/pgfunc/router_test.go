// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFunctions_QueryErrors(t *testing.T) {
	const timeout = 50 * time.Millisecond
	type testCase struct {
		cfg        Config
		ctx        func() (context.Context, context.CancelFunc)
		holdConn   bool  // another request holds the only Function connection
		queryErr   error // the first query fails with this error
		wantStatus int
		wantInMsg  string
	}
	expired := func() (context.Context, context.CancelFunc) {
		return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	}
	canceled := func() (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		return ctx, cancel
	}
	background := func() (context.Context, context.CancelFunc) { return context.Background(), func() {} }

	tests := map[string]testCase{
		"request canceled": {
			cfg: Config{Timeout: time.Second}, ctx: canceled, wantStatus: 499, wantInMsg: "canceled",
		},
		"request deadline passed": {
			cfg: Config{Timeout: time.Second}, ctx: expired, wantStatus: 504, wantInMsg: "request deadline",
		},
		"job timeout while the connection is held": {
			cfg: Config{Timeout: timeout}, ctx: background, holdConn: true, wantStatus: 504, wantInMsg: "(timeout)",
		},
		"query error": {
			cfg: Config{Timeout: time.Second}, ctx: background, queryErr: errors.New("permission denied"),
			wantStatus: 500, wantInMsg: "permission denied",
		},
	}

	for _, method := range []string{topQueriesMethodID, runningQueriesMethodID} {
		for name, tc := range tests {
			t.Run(method+"/"+name, func(t *testing.T) {
				db, mock, err := sqlmock.New()
				require.NoError(t, err)
				defer func() { _ = db.Close() }()
				db.SetMaxOpenConns(1)
				if tc.queryErr != nil {
					mock.ExpectQuery(".").WillReturnError(tc.queryErr)
				}
				if tc.holdConn {
					conn, err := db.Conn(context.Background())
					require.NoError(t, err)
					defer func() { _ = conn.Close() }()
				}
				r := newRouter(testDeps{db: db}, tc.cfg)

				ctx, cancel := tc.ctx()
				defer cancel()
				start := time.Now()
				resp := r.Handle(ctx, method, funcapi.ResolvedParams{})

				assert.Equal(t, tc.wantStatus, resp.Status, resp.Message)
				assert.Contains(t, resp.Message, tc.wantInMsg)
				assert.Less(t, time.Since(start), 5*time.Second, "the request must be bounded")
				require.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func TestFunctions_TopQueriesTimeoutOption(t *testing.T) {
	db, _, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	cfg := Config{Timeout: time.Minute}
	cfg.Functions.TopQueries.Timeout = confopt.Duration(50 * time.Millisecond)
	r := newRouter(testDeps{db: db}, cfg)

	resp := r.Handle(context.Background(), topQueriesMethodID, funcapi.ResolvedParams{})
	assert.Equal(t, 504, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "(functions.top_queries.timeout)")

	_, err = r.MethodParams(context.Background(), topQueriesMethodID)
	assert.ErrorIs(t, err, context.DeadlineExceeded, "parameter detection is bounded too")
}

func TestFunctions_BeforePoolExists(t *testing.T) {
	r := newRouter(testDeps{}, Config{Timeout: time.Second})
	for _, method := range []string{topQueriesMethodID, runningQueriesMethodID} {
		resp := r.Handle(context.Background(), method, funcapi.ResolvedParams{})
		assert.Equal(t, 503, resp.Status, method)
	}
}
