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

// statsInfoView holds the facts about all of pg_stat_statements, such as the last reset. Extension 1.9 added it.
const statsInfoView = "pg_stat_statements_info"

// statsView is an installed query statistics extension and the schema holding its view.
type statsView struct {
	name           statsExtension
	schema         string
	untrustedOwner string // see UntrustedOwnerSQL; a view with one must not be read
	hasInfo        bool   // the extension also owns statsInfoView, and the role may read it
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
	return funcapi.UnavailableResponse(UntrustedOwnerReason(string(s.name), s.untrustedOwner))
}

// UntrustedOwnerSQL says which role can put other code behind the names of extension e in schema n, such as
// "role app owns schema public", or is empty when no role can. PostgreSQL would run that code with the monitoring
// role's rights.
//
// A check of the objects cannot replace the check of their owners. The owner of the schema can rename it and create
// another one with its name, also while a transaction holds a lock on the view. The owner of the extension can move it,
// and the owner of a view or function can redefine it in place. So each of them must be able to become the monitoring
// role anyway: with SET ROLE, or, unless the monitoring role is a superuser, by granting it to itself. The ADMIN option
// allows that grant, and before PostgreSQL 16 so does CREATEROLE. The monitoring role is the session user, because the
// code could undo a SET ROLE of the session.
//
// From PostgreSQL 16, a membership may allow neither SET ROLE nor inheritance, but pg_has_role reports the ADMIN option
// through such memberships too. So "route" collects, from the monitoring role up, every role that can become it. Its
// "inherited" column is true when inheriting from that role is enough, because the ADMIN option can be inherited.
const UntrustedOwnerSQL = `coalesce((
  SELECT pg_catalog.format('role %I owns %s', o.rolname, owned.object)
  FROM (
    SELECT 1 AS priority, pg_catalog.format('schema %I', n.nspname) AS object, CASE
      WHEN n.nspowner OPERATOR(pg_catalog.=) (
        SELECT b.oid FROM pg_catalog.pg_roles b WHERE b.rolname OPERATOR(pg_catalog.=) 'pg_database_owner'
      ) THEN (
        SELECT db.datdba FROM pg_catalog.pg_database db
        WHERE db.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
      )
      ELSE n.nspowner END AS owner
    UNION ALL
    SELECT 2, pg_catalog.format('extension %I', e.extname), e.extowner
    UNION ALL
    SELECT 3, pg_catalog.format('view %I.%I', n.nspname, v.relname), v.relowner
    FROM pg_catalog.pg_depend m JOIN pg_catalog.pg_class v ON v.oid OPERATOR(pg_catalog.=) m.objid
    WHERE m.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_class'::pg_catalog.regclass
      AND m.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_extension'::pg_catalog.regclass
      AND m.refobjid OPERATOR(pg_catalog.=) e.oid AND m.deptype OPERATOR(pg_catalog.=) 'e'
    UNION ALL
    SELECT 4, pg_catalog.format('function %I.%I', n.nspname, f.proname), f.proowner
    FROM pg_catalog.pg_depend m JOIN pg_catalog.pg_proc f ON f.oid OPERATOR(pg_catalog.=) m.objid
    WHERE m.classid OPERATOR(pg_catalog.=) 'pg_catalog.pg_proc'::pg_catalog.regclass
      AND m.refclassid OPERATOR(pg_catalog.=) 'pg_catalog.pg_extension'::pg_catalog.regclass
      AND m.refobjid OPERATOR(pg_catalog.=) e.oid AND m.deptype OPERATOR(pg_catalog.=) 'e'
  ) owned
  JOIN pg_catalog.pg_roles o ON o.oid OPERATOR(pg_catalog.=) owned.owner
  JOIN pg_catalog.pg_roles monitoring ON monitoring.rolname OPERATOR(pg_catalog.=) session_user
  WHERE NOT CASE
    WHEN pg_catalog.current_setting('server_version_num')::pg_catalog.int4 OPERATOR(pg_catalog.>=) 160000
    THEN pg_catalog.pg_has_role(o.oid, monitoring.oid, 'SET')
      OR EXISTS (
        WITH RECURSIVE route(oid, inherited) AS (
          SELECT monitoring.oid, false
          UNION
          SELECT m.member, allows.grant OR allows.inherit
          FROM route
          JOIN pg_catalog.pg_auth_members m ON m.roleid OPERATOR(pg_catalog.=) route.oid
          JOIN pg_catalog.pg_roles r ON r.oid OPERATOR(pg_catalog.=) m.roleid
          CROSS JOIN LATERAL (SELECT
            m.admin_option AND NOT r.rolsuper AS "grant",
            route.inherited AND pg_catalog.pg_has_role(m.member, m.roleid, 'USAGE') AS "inherit",
            pg_catalog.pg_has_role(m.member, m.roleid, 'SET') AS "set") allows
          WHERE allows.grant OR allows.inherit OR allows.set
        )
        SELECT 1 FROM route WHERE route.oid OPERATOR(pg_catalog.=) o.oid)
    ELSE pg_catalog.pg_has_role(o.oid, monitoring.oid, 'MEMBER') OR (NOT monitoring.rolsuper AND o.rolcreaterole)
    END
  ORDER BY owned.priority, owned.object
  LIMIT 1
), '')`

// UntrustedOwnerReason says why Netdata does not read an extension for which UntrustedOwnerSQL is not empty.
func UntrustedOwnerReason(extension, untrustedOwner string) string {
	return fmt.Sprintf("%s is not read: %s and could make Netdata run other code with the monitoring role's rights. "+
		"Drop the extension and create it again as a superuser in a schema that a superuser owns, or grant the "+
		"monitoring role to this role if you trust it with those rights",
		extension, untrustedOwner)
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
