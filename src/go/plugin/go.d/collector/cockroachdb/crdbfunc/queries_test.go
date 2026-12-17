// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

type testDeps struct {
	db    *sql.DB
	opens int
}

func (d *testDeps) OpenDB(context.Context) (*sql.DB, error) {
	d.opens++
	return d.db, nil
}

func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	deps := &testDeps{
		db: db,
	}
	router := NewRouter(deps, Config{
		TopQueries: QueryConfig{
			Limit:   5,
			Timeout: time.Second,
		},
		RunningQueries: QueryConfig{
			Limit:   7,
			Timeout: time.Second,
		},
	})
	defer router.Cleanup(t.Context())
	mock.ExpectQuery("FROM crdb_internal.cluster_statement_statistics .* ORDER BY totalTime DESC").WithArgs(5).
		WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	mock.ExpectQuery("FROM .SHOW CLUSTER STATEMENTS. AS s ORDER BY elapsedMs DESC").WithArgs(7).
		WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	mock.ExpectClose()
	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Module:        "cockroachdb",
		Methods:       Methods(),
		Handler:       router,
		JobSelectable: true,
	})
	assert.Equal(t, 1, deps.opens)
	router.Cleanup(t.Context())
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRouter_Disabled(t *testing.T) {
	deps := &testDeps{}
	disabled := QueryConfig{
		Disabled: true,
	}
	router := NewRouter(deps, Config{
		TopQueries:     disabled,
		RunningQueries: disabled,
	})
	for _, method := range Methods() {
		_, err := router.MethodParams(t.Context(), method.ID)
		require.Error(t, err)
		assert.Equal(t, 503, router.Handle(t.Context(), method.ID, nil).Status)
	}
	assert.Zero(t, deps.opens)
}

func TestRouter_RunningQueries(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	router := NewRouter(&testDeps{
		db: db,
	}, Config{
		RunningQueries: QueryConfig{
			Limit:   2,
			Timeout: time.Second,
		},
	})
	defer router.Cleanup(t.Context())

	rows := sqlmock.NewRows([]string{"id", "query", "user", "app", "client", "node", "session", "phase", "distributed", "start", "elapsed"}).
		AddRow("q1", strings.Repeat("x", 5000), "user-a", "app", "client", "1", "s1", "executing", "false", "start", 3.5).
		AddRow("q2", nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	mock.ExpectQuery("ORDER BY elapsedMs DESC NULLS LAST").WithArgs(2).WillReturnRows(rows).RowsWillBeClosed()
	params := funcapi.ResolvedParams{
		"__sort": {Options: []funcapi.ParamOption{{Column: "unknown"}}},
	}
	resp := router.Handle(t.Context(), "running-queries", params)
	require.Equal(t, 200, resp.Status, resp.Message)
	data, ok := resp.Data.([][]any)
	require.True(t, ok)
	require.Len(t, data, 2)
	assert.Equal(t, "elapsedMs", resp.DefaultSortColumn)
	assert.Equal(t, "q1", data[0][0])
	assert.Equal(t, strings.Repeat("x", 4093)+"...", data[0][1])
	assert.Equal(t, 3.5, data[0][10])
	assert.Equal(t, []any{"q2", "", "", "", "", "", "", "", "", "", float64(0)}, data[1])
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRouter_TopQueries(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	router := NewRouter(&testDeps{
		db: db,
	}, Config{
		TopQueries: QueryConfig{
			Limit:   3,
			Timeout: time.Second,
		},
	})
	defer router.Cleanup(t.Context())
	mock.ExpectQuery("ORDER BY rowsRead DESC NULLS LAST").WithArgs(3).WillReturnRows(sqlmock.NewRows([]string{"empty"}))
	params := funcapi.ResolvedParams{
		"__sort": {Options: []funcapi.ParamOption{{Column: "rowsRead"}}},
	}
	resp := router.Handle(t.Context(), "top-queries", params)
	require.Equal(t, 200, resp.Status, resp.Message)
	assert.Equal(t, "rowsRead", resp.DefaultSortColumn)
	assert.NotEmpty(t, resp.ChartingConfig)
	require.NoError(t, mock.ExpectationsWereMet())
}
