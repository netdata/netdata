// SPDX-License-Identifier: GPL-3.0-or-later

package oracledbfunc

import (
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

func TestQueries(t *testing.T) {
	for name, tt := range map[string]struct {
		limit int
		sql   string
		rows  *sqlmock.Rows
		want  []any
		sort  string
	}{
		"top-queries": {
			limit: 17,
			sql:   `FROM v\$sqlstats s LEFT JOIN all_users .*ORDER BY totalTime DESC NULLS LAST FETCH FIRST 17 ROWS ONLY`,
			rows: sqlmock.NewRows([]string{"sqlId", "query", "schema", "executions", "totalTime", "avgTime", "cpuTime", "bufferGets", "diskReads", "rowsProcessed", "parseCalls"}).
				AddRow("id", "SELECT 1", "app", 3, 6.6, 2.2, 1.3, 25, 4, 12, nil),
			want: []any{"id", "SELECT 1", "app", int64(3), 6.6, 2.2, 1.3, int64(25), int64(4), int64(12), int64(0)},
			sort: "totalTime",
		},
		"running-queries": {
			sql: `FROM v\$session s .*ORDER BY lastCallMs DESC NULLS LAST FETCH FIRST 500 ROWS ONLY`,
			rows: sqlmock.NewRows([]string{"sessionId", "username", "status", "type", "sqlId", "query", "lastCallMs", "sqlExecStart", "module", "action", "program", "machine"}).
				AddRow("12,3", "app", "ACTIVE", "USER", "id", strings.Repeat("x", 5000), 42, "time", "module", nil, "program", "host"),
			want: []any{"12,3", "app", "ACTIVE", "USER", "id", strings.Repeat("x", 4093) + "...", float64(42), "time", "module", "", "program", "host"},
			sort: "lastCallMs",
		},
	} {
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New()
			require.NoError(t, err)
			defer db.Close()
			router := NewRouter(db, Config{
				TopQueries: QueryConfig{
					Limit: tt.limit,
				},
			}, confopt.Duration(time.Second))
			if name == topQueriesMethodID {
				for range 2 {
					mock.ExpectQuery(`SELECT \* FROM v\$sqlstats WHERE 1=0`).
						WillReturnRows(sqlmock.NewRows([]string{"PARSING_SCHEMA_ID"})).
						RowsWillBeClosed()
				}
			}
			mock.ExpectQuery(tt.sql).WillReturnRows(tt.rows).RowsWillBeClosed()
			params, err := router.MethodParams(t.Context(), name)
			require.NoError(t, err)
			response := router.Handle(t.Context(), name, funcapi.ResolveParams(params, nil))
			require.Equal(t, 200, response.Status, response.Message)
			assert.Equal(t, tt.sort, response.DefaultSortColumn)
			assert.Equal(t, [][]any{tt.want}, response.Data)
			assert.Len(t, response.Columns, len(tt.want))
			assert.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

func TestQueriesDisabled(t *testing.T) {
	disabled := QueryConfig{
		Disabled: true,
	}
	router := NewRouter(nil, Config{
		TopQueries:     disabled,
		RunningQueries: disabled,
	}, confopt.Duration(time.Second))
	for _, method := range Methods() {
		t.Run(method.ID, func(t *testing.T) {
			_, err := router.MethodParams(t.Context(), method.ID)
			require.Error(t, err)
			assert.Equal(t, 503, router.Handle(t.Context(), method.ID, nil).Status)
		})
	}
}

// The dashboard stacks the columns of a chart in one bar, so only a column that adds up to a total has a chart.
func TestTopQueries_ChartsOnlyTotals(t *testing.T) {
	for _, col := range topQueriesColumns {
		if col.Chart != nil {
			assert.Equal(t, funcapi.FieldSummarySum, col.Summary, col.Name)
		}
	}
}
