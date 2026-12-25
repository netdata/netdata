// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// statsExtension names a supported query statistics view; each extension names its view after itself.
type statsExtension string

const (
	extPgStatMonitor    statsExtension = "pg_stat_monitor"
	extPgStatStatements statsExtension = "pg_stat_statements"
)

// statsView is an installed query statistics extension and the schema holding its view.
type statsView struct {
	name           statsExtension
	schema         string
	untrustedOwner string // see UntrustedOwnerSQL; a view with one must not be read
}

func (s statsView) found() bool { return s.name != "" }

func (s statsView) qualifiedView() string {
	return pgx.Identifier{s.schema, string(s.name)}.Sanitize()
}

// refusal reports why the view must not be read, or nil when it may be.
func (s statsView) refusal() *funcapi.FunctionResponse {
	if s.untrustedOwner == "" {
		return nil
	}
	return funcapi.UnavailableResponse(UntrustedOwnerReason(string(s.name), s.schema, s.untrustedOwner))
}

// UntrustedOwnerSQL returns the name of a role that can replace the objects of extension e in schema n with its own,
// or an empty string. PostgreSQL runs the functions of such objects with the monitoring role's rights.
//
// A check of the objects themselves cannot prevent this. The owner of the schema can rename it at any time and create
// another one with its name, also while a transaction holds a lock on the view, and the owner of the extension can
// move it. So both owners must be superusers or roles that have the monitoring role's rights anyway: its members, and
// before PostgreSQL 16 every role with CREATEROLE, which can grant itself any role except a superuser.
const UntrustedOwnerSQL = `coalesce((
  SELECT o.rolname::pg_catalog.text
  FROM pg_catalog.pg_roles o
  WHERE o.oid OPERATOR(pg_catalog.=) ANY (ARRAY[e.extowner, CASE
      WHEN n.nspowner OPERATOR(pg_catalog.=) (
        SELECT b.oid FROM pg_catalog.pg_roles b WHERE b.rolname OPERATOR(pg_catalog.=) 'pg_database_owner'
      ) THEN (
        SELECT d.datdba FROM pg_catalog.pg_database d
        WHERE d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
      )
      ELSE n.nspowner END])
    AND NOT pg_catalog.pg_has_role(o.oid, current_user, 'MEMBER')
    AND NOT (o.rolcreaterole
      AND pg_catalog.current_setting('server_version_num')::pg_catalog.int4 OPERATOR(pg_catalog.<) 160000
      AND pg_catalog.current_setting('is_superuser') OPERATOR(pg_catalog.=) 'off')
  LIMIT 1
), '')`

// UntrustedOwnerReason says why Netdata does not read an extension for which UntrustedOwnerSQL names a role.
func UntrustedOwnerReason(extension, schema, owner string) string {
	return fmt.Sprintf("%s is not read: role %q can replace its objects in schema %q, and PostgreSQL would run the "+
		"replacements with the monitoring role's rights. Move the extension to a schema owned by a superuser or by a "+
		"member of the monitoring role, or set dsn to a database where it is in one", extension, owner, schema)
}

// Choose the installed provider before testing its view. An unusable preferred provider must be reported.
const preferredStatsProviderSQL = `
SELECT e.oid, e.extname, e.extversion, e.extnamespace, n.nspname, ` + UntrustedOwnerSQL + ` AS untrusted_owner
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
