// SPDX-License-Identifier: GPL-3.0-or-later

package crdbfunc

import (
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
)

// The server looks up a function without a schema on the search_path, which the owner of the database can change. Such
// a call can run the owner's function with the rights of the monitoring user. Operators and the type names in the queries
// need no schema: CockroachDB has no user-defined operators, and such a type name always means the built-in type.
func TestQueries_FunctionsHaveSchema(t *testing.T) {
	var queries []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, query string) error {
		queries = append(queries, query)
		return nil
	})))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	mock.ExpectQuery("top").WillReturnRows(sqlmock.NewRows(nil))
	mock.ExpectQuery("running").WillReturnRows(sqlmock.NewRows(nil))
	router := NewRouter(&testDeps{db: db}, FunctionsConfig{Timeout: confopt.Duration(5 * time.Second)})

	for _, method := range Methods() {
		resp := router.Handle(t.Context(), method.ID, nil)
		assert.Equal(t, 200, resp.Status, resp.Message)
	}

	require.Len(t, queries, len(Methods()))
	for _, query := range queries {
		assert.Empty(t, functionsWithoutSchema(query), query)
	}
}

var (
	reString = regexp.MustCompile(`'[^']*'`)
	reCall   = regexp.MustCompile(`[\w.]+\s*\(`)
	// Functions of the pg_catalog schema, and syntax.
	reNoLookup = regexp.MustCompile(`^(pg_catalog\.\w+|CAST|COALESCE|EXTRACT|FROM)\s*\($`)
)

func functionsWithoutSchema(query string) []string {
	calls := reCall.FindAllString(reString.ReplaceAllString(query, "''"), -1)
	return slices.DeleteFunc(calls, reNoLookup.MatchString)
}
