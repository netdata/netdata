// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The server looks up a name without a schema on the search_path. The owner of the database can change that path, and
// other users can add objects to its schemas, so such a name can run their code with the rights of the monitoring user.
func TestQueries_NamesHaveSchema(t *testing.T) {
	var queries []string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, query string) error {
		queries = append(queries, query)
		return nil
	})))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	mock.ExpectQuery("view").WillReturnRows(sqlmock.NewRows([]string{"nspname", "attname", "info"}).
		AddRow("monitoring", "total_exec_time", true))
	mock.ExpectQuery("top").WillReturnRows(sqlmock.NewRows(nil))
	mock.ExpectQuery("last reset").WillReturnRows(sqlmock.NewRows([]string{"stats_reset"}).AddRow(time.Now()))
	mock.ExpectQuery("running").WillReturnRows(sqlmock.NewRows(nil))
	router := NewRouter(&testDeps{db: db}, FunctionsConfig{}, testTimeout)

	for _, method := range Methods() {
		resp := router.Handle(t.Context(), method.ID, nil)
		assert.Equal(t, 200, resp.Status, resp.Message)
	}

	require.NoError(t, mock.ExpectationsWereMet())
	for _, query := range queries {
		assert.Empty(t, namesWithoutSchema(query), query)
	}
}

var (
	// The server also looks up a name in a string that becomes a regclass, regtype or the like.
	reNameInString = regexp.MustCompile(`'[^'.]*'::pg_catalog\.reg\w+`)

	reString    = regexp.MustCompile(`'[^']*'`)
	reQualified = regexp.MustCompile(`OPERATOR\(pg_catalog\.[^)]+\)|\bpg_catalog\.\w+|"[^"]+"\."[^"]+"`)
	// The last line has the syntax that looks up an operator without showing it.
	reLookup = regexp.MustCompile(`(?i)\w+\s*\(` +
		`|::\s*\w+` +
		`|\b(FROM|JOIN)\s+\w+` +
		`|[-+*/<>=~!@#%^&|]+` +
		`|\bCASE\s+\w+|\bDISTINCT\s+FROM\b|\b(I?LIKE|SIMILAR|BETWEEN)\b`)
	// Syntax, and "Q" for a qualified name.
	reNoLookup = regexp.MustCompile(`^(Q|ANY|WHEN|COALESCE|EXTRACT|FROM)\s*\($|^::Q$|^(FROM|JOIN)\s+Q$|^CASE\s+WHEN$`)
)

// namesWithoutSchema returns the functions, types, relations and operators that a query names without a schema.
func namesWithoutSchema(query string) []string {
	names := reNameInString.FindAllString(query, -1)
	query = reString.ReplaceAllString(query, "''")
	query = reQualified.ReplaceAllString(query, "Q")
	return append(names, slices.DeleteFunc(reLookup.FindAllString(query, -1), reNoLookup.MatchString)...)
}
