// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncQueryPlan_Disabled(t *testing.T) {
	// The Function is on by default; functions.query_plan.disabled turns it off, and a disabled Function runs no query.
	cfg := Config{}
	cfg.Functions.QueryPlan.Disabled = true
	pt := newPlanTest(t, cfg)

	resp := pt.handle(funcapi.RawMethodRequest{
		Info: true,
	})

	require.Equal(t, 503, resp.Status, resp.Message)
	assert.Contains(t, resp.Message, "disabled")
	assert.Contains(t, resp.Message, "functions.query_plan.disabled")
}

func TestFuncQueryPlan_CanceledBeforeListing(t *testing.T) {
	pt := newPlanTest(t, Config{})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()

	for _, tc := range []struct {
		ctx    context.Context
		status int
	}{
		{canceled, 499},
		{expired, 504},
	} {
		resp := pt.router.HandleRaw(tc.ctx, funcapi.RawMethodRequest{Method: queryPlanMethodID})
		require.Equal(t, tc.status, resp.Status, resp.Message)
		assert.Nil(t, resp.Data)
	}
	assert.Empty(t, pt.databases)
}

func TestFuncQueryPlan_Errors(t *testing.T) {
	tests := map[string]struct {
		connectErr error
		fail       map[string]error
		plan       string // EXPLAIN output fixture
		wantStatus int
		wantMsg    string
	}{
		"connection refused": {
			connectErr: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "42501",
				Message:  `permission denied for database "shop"`,
			},
			wantStatus: 500,
			wantMsg:    `failed to connect to database "shop": FATAL: permission denied for database "shop"`,
		},
		"target connection canceled": {
			connectErr: context.Canceled,
			wantStatus: 499,
			wantMsg:    "query canceled",
		},
		"target connection deadline": {
			connectErr: context.DeadlineExceeded,
			wantStatus: 504,
			wantMsg:    "query timed out",
		},
		"connection limit": {
			connectErr: &pgconn.PgError{
				Severity: "FATAL",
				Code:     "53300",
				Message:  `too many connections for role "netdata"`,
			},
			wantStatus: 503,
			wantMsg:    `refused a connection to database "shop" because of a connection limit`,
		},
		"connection limit at begin": {
			fail:       map[string]error{"BEGIN": &pgconn.PgError{Code: "53300"}},
			wantStatus: 503,
			wantMsg:    `refused a connection to database "shop" because of a connection limit`,
		},
		"several statements": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "42601",
				Message: "cannot insert multiple commands into a prepared statement",
			}},
			wantStatus: 400,
			wantMsg:    "cannot insert multiple commands into a prepared statement",
		},
		"missing privilege": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "42501",
				Message: "permission denied for table orders",
			}},
			wantStatus: 400,
			wantMsg:    "permission denied for table orders",
		},
		"encoding error on the target": {
			fail: map[string]error{"PREPARE": &pgconn.PgError{
				Code:    "22P05",
				Message: "character has no equivalent in the target encoding",
			}},
			wantStatus: 500,
			wantMsg:    "character has no equivalent in the target encoding",
		},
		"locked table": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "55P03",
				Message: `canceling statement due to lock timeout`,
			}},
			wantStatus: 503,
			wantMsg:    "locked",
		},
		"statement timeout": {
			fail: map[string]error{"EXPLAIN": &pgconn.PgError{
				Code:    "57014",
				Message: "canceling statement due to statement timeout",
			}},
			wantStatus: 504,
			wantMsg:    "canceling statement due to statement timeout",
		},
		"data-modifying plan": {
			plan:       "pg17_update.json",
			wantStatus: 400,
			wantMsg:    reasonModifiesData,
		},
		"server error": {
			fail: map[string]error{"BEGIN": &pgconn.PgError{
				Code:    "XX000",
				Message: "internal error",
			}},
			wantStatus: 500,
			wantMsg:    "failed to start a read-only transaction",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			pt := newPlanTest(t, Config{})
			pt.conn.fail, pt.connectErr = tc.fail, tc.connectErr
			if tc.plan != "" {
				pt.conn.plan = readPlanFixture(t, tc.plan)
			}
			pt.expectVersion("170002")
			pt.expectStatements(stmtJoin)

			resp := pt.handle(funcapi.RawMethodRequest{})
			require.Equal(t, tc.wantStatus, resp.Status, resp.Message)
			assert.Contains(t, resp.Message, tc.wantMsg)
			assert.Equal(t, tc.connectErr == nil, pt.conn.closed, "an opened plan connection is closed")
		})
	}
}
