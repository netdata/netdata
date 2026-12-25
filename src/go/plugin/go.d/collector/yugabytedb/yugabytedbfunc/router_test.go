// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestMetadataDocumentsFunctions(t *testing.T) {
	metadata, err := os.ReadFile("../metadata.yaml")
	require.NoError(t, err)
	router, mock, _ := newTestRouter(t, FunctionsConfig{})
	mock.MatchExpectationsInOrder(false)
	expectTimeColumn(mock, "total_exec_time")
	mock.ExpectQuery(`FROM "pg_catalog"\."pg_stat_statements"`).WillReturnRows(sqlmock.NewRows(nil))
	mock.ExpectQuery("FROM pg_catalog.pg_stat_activity").WillReturnRows(sqlmock.NewRows(nil))

	collecttest.AssertMetadataDocumentsFunctions(t, metadata, collecttest.MetadataFunctionsCheck{
		Module:        "yugabytedb",
		Methods:       Methods(),
		Handler:       router,
		JobSelectable: true,
	})
}

func TestRouter_UnknownMethod(t *testing.T) {
	router, _, deps := newTestRouter(t, FunctionsConfig{})

	_, err := router.MethodParams(t.Context(), "no-such-method")
	assert.Error(t, err)
	assert.Equal(t, 404, router.Handle(t.Context(), "no-such-method", nil).Status)
	assert.Zero(t, deps.opened)
}

func TestRouter_FunctionsShareOnePool(t *testing.T) {
	router, mock, deps := newTestRouter(t, FunctionsConfig{})
	for range 2 {
		expectTimeColumn(mock, "total_exec_time")
		mock.ExpectQuery(`FROM "pg_catalog"\."pg_stat_statements"`).WillReturnRows(sqlmock.NewRows(nil))
		mock.ExpectQuery("FROM pg_catalog.pg_stat_activity").WillReturnRows(sqlmock.NewRows(nil))
	}
	mock.ExpectClose()

	for range 2 {
		for _, method := range Methods() {
			resp := router.Handle(t.Context(), method.ID, nil)
			require.Equal(t, 200, resp.Status, resp.Message)
		}
	}
	assert.Equal(t, 1, deps.opened)

	router.Cleanup(t.Context())
	router.Cleanup(t.Context())
	assert.NoError(t, mock.ExpectationsWereMet())
}

// testDeps opens a mock pool, or fails with err.
type testDeps struct {
	db     *sql.DB
	err    error
	opened int
}

func (d *testDeps) OpenDB(context.Context) (*sql.DB, error) {
	if d.err != nil {
		return nil, d.err
	}
	d.opened++
	return d.db, nil
}

const testTimeout = 5 * time.Second

func newTestRouter(t *testing.T, cfg FunctionsConfig) (funcapi.MethodHandler, sqlmock.Sqlmock, *testDeps) {
	t.Helper()
	return newTestRouterWithTimeout(t, cfg, testTimeout)
}

func newTestRouterWithTimeout(
	t *testing.T, cfg FunctionsConfig, timeout time.Duration,
) (funcapi.MethodHandler, sqlmock.Sqlmock, *testDeps) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	deps := &testDeps{
		db: db,
	}
	return NewRouter(deps, cfg, timeout), mock, deps
}

const statementsViewQuery = `FROM pg_catalog\.pg_extension`

// expectTimeColumn answers which name the total time has in pg_stat_statements, on a server that does not tell when the
// statistics were last reset.
func expectTimeColumn(mock sqlmock.Sqlmock, name string) {
	expectStatementsView(mock, "pg_catalog", name, false)
}

func expectStatementsView(mock sqlmock.Sqlmock, schema, timeColumn string, hasInfo bool) {
	mock.ExpectQuery(statementsViewQuery).
		WillReturnRows(sqlmock.NewRows([]string{"nspname", "attname", "info"}).AddRow(schema, timeColumn, hasInfo))
}
