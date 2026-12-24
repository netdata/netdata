// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFuncTopQueries_NamesThePeriod(t *testing.T) {
	const resetQuery = `SELECT stats_reset FROM "extensions"\."pg_stat_statements_info"`
	pgssWithInfo := pgssSource
	pgssWithInfo.hasInfo = true

	tests := map[string]struct {
		view       statsView
		cols       map[string]bool
		mock       func(mock sqlmock.Sqlmock)
		wantChoice string
		wantHelp   string
	}{
		"last reset": {
			view: pgssWithInfo,
			cols: pgssColumns111,
			mock: func(mock sqlmock.Sqlmock) {
				reset := time.Date(2026, 12, 21, 1, 5, 9, 0, time.FixedZone("", 11*60*60))
				mock.ExpectQuery(resetQuery).WillReturnRows(sqlmock.NewRows([]string{"stats_reset"}).AddRow(reset))
			},
			wantChoice: "Number of Calls, since 2026-12-20",
			wantHelp:   "since 2026-12-20 14:05 UTC, when the statistics were last reset",
		},
		"extension without the time of the last reset": {
			view:       pgssSource,
			cols:       pgssColumns17,
			mock:       func(sqlmock.Sqlmock) {},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "since the statistics were last reset",
		},
		"time of the last reset cannot be read": {
			view: pgssWithInfo,
			cols: pgssColumns111,
			mock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery(resetQuery).WillReturnError(errors.New("permission denied"))
			},
			wantChoice: "Number of Calls, since last reset",
			wantHelp:   "since the statistics were last reset",
		},
		"pg_stat_monitor": {
			view:       pgsmSource,
			cols:       pgsmColumns24,
			mock:       func(mock sqlmock.Sqlmock) { expectRetainedBuckets(mock, 600) },
			wantChoice: "Number of Calls, last 10 minutes",
			wantHelp:   "in the last 10 minutes, from pg_stat_monitor",
		},
		"pg_stat_monitor settings cannot be read": {
			view: pgsmSource,
			cols: pgsmColumns24,
			mock: func(mock sqlmock.Sqlmock) {
				mock.ExpectQuery("pg_settings").WillReturnError(errors.New("permission denied"))
			},
			wantChoice: "Number of Calls",
			wantHelp:   "in the time buckets that pg_stat_monitor keeps",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r, mock := newMockRouter(t)
			expectStatsSource(mock, test.view)
			expectViewColumns(mock, test.view, test.cols)
			test.mock(mock)
			mock.ExpectQuery("GROUP BY").WillReturnRows(sqlmock.NewRows(nil))

			resp := r.Handle(t.Context(), topQueriesMethodID, nil)
			require.Equal(t, 200, resp.Status, resp.Message)
			assert.Contains(t, resp.Help, test.wantHelp)
			assert.Equal(t, test.wantChoice, sortChoice(t, resp.RequiredParams, "calls"))

			// The next info request lists the same choices without a query.
			params, err := r.MethodParams(t.Context(), topQueriesMethodID)
			require.NoError(t, err)
			assert.Equal(t, resp.RequiredParams, params)
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestWholeUnits(t *testing.T) {
	tests := map[string]struct {
		duration time.Duration
		want     string
	}{
		"minutes":         {duration: 10 * time.Minute, want: "10 minutes"},
		"one minute":      {duration: time.Minute, want: "minute"},
		"hours":           {duration: 10 * time.Hour, want: "10 hours"},
		"not whole hours": {duration: 90 * time.Minute, want: "90 minutes"},
		"seconds":         {duration: 90 * time.Second, want: "90 seconds"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, test.want, wholeUnits(test.duration))
		})
	}
}

func sortChoice(t *testing.T, params []funcapi.ParamConfig, id string) string {
	t.Helper()
	require.Len(t, params, 1)
	for _, opt := range params[0].Options {
		if opt.ID == id {
			return opt.Name
		}
	}
	require.Failf(t, "no sort choice", "id %q", id)
	return ""
}
