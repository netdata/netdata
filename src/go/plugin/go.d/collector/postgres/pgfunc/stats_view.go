// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// statsExtension names a supported query statistics view; each extension names its view after itself.
type statsExtension string

const (
	extPgStatMonitor    statsExtension = "pg_stat_monitor"
	extPgStatStatements statsExtension = "pg_stat_statements"
)

// statsInfoView holds the facts about all of pg_stat_statements, such as the last reset. Extension 1.9 added it.
const statsInfoView = "pg_stat_statements_info"

// statsView is an installed query statistics extension and the schema holding its view.
type statsView struct {
	name    statsExtension
	schema  string
	hasInfo bool // the extension also owns statsInfoView, and the role may read it
}

func (s statsView) found() bool { return s.name != "" }

func (s statsView) qualifiedView() string {
	return pgx.Identifier{s.schema, string(s.name)}.Sanitize()
}

// Choose the installed provider before testing its view. An unusable preferred provider must be reported.
const preferredStatsProviderSQL = `
SELECT e.oid, e.extname, e.extversion, e.extnamespace, n.nspname
FROM pg_catalog.pg_extension e
JOIN pg_catalog.pg_namespace n ON n.oid OPERATOR(pg_catalog.=) e.extnamespace
WHERE e.extname OPERATOR(pg_catalog.=) ANY (ARRAY['pg_stat_monitor', 'pg_stat_statements']::pg_catalog.name[])
ORDER BY (e.extname OPERATOR(pg_catalog.=) 'pg_stat_monitor') DESC
LIMIT 1`

// noQueryStatsResponse says how to install a query statistics extension.
func noQueryStatsResponse() *funcapi.FunctionResponse {
	return funcapi.UnavailableResponse("No query statistics extension is installed in this database. " +
		"Choose pg_stat_monitor (recommended) or pg_stat_statements. Check SHOW shared_preload_libraries. " +
		"If the chosen library is missing, append it to the existing list in the server configuration and restart PostgreSQL. " +
		"Then connect to this database and run CREATE EXTENSION pg_stat_monitor or CREATE EXTENSION pg_stat_statements for the chosen library.")
}

func readColumnNames(ctx context.Context, db queryer, query string, args ...any) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols := make(map[string]bool)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		cols[name] = true
	}
	return cols, rows.Err()
}
