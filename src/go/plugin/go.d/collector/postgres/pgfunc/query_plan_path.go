// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type planSearchPath struct {
	value  string
	source string
}

// StartupMessage uses the catalog bytes of datname, even when the client reads SQL results in UTF8.
// On a UTF8 server namesend already returns those bytes, including shared names created in another encoding.
const databaseStartupBytesSQL = `CASE WHEN pg_catalog.getdatabaseencoding() OPERATOR(pg_catalog.=) 'UTF8'::pg_catalog.name
  THEN pg_catalog.namesend(d.datname)
  ELSE pg_catalog.convert_to(d.datname::pg_catalog.text, pg_catalog.getdatabaseencoding()) END`

// This query runs under the startup path, before collector setup pins pg_catalog.
const planStartupSQL = `SELECT pg_catalog.current_setting('server_version_num'::pg_catalog.text),
  s.setting, s.source, current_user, d.datname, d.oid, pg_catalog.encode(` + databaseStartupBytesSQL + `, 'hex'::pg_catalog.text)
FROM pg_catalog.pg_settings s
JOIN pg_catalog.pg_database d ON d.datname OPERATOR(pg_catalog.=) pg_catalog.current_database()
WHERE s.name OPERATOR(pg_catalog.=) 'search_path'::pg_catalog.text`

// PostgreSQL applies role-in-database, role, database and all-roles settings in that order.
const searchPathSQL = `
SELECT substr(c, strpos(c, '=') + 1),
  CASE WHEN s.setrole <> 0 AND s.setdatabase <> 0 THEN 'role in database'
       WHEN s.setrole <> 0 THEN 'role'
       WHEN s.setdatabase <> 0 THEN 'database'
       ELSE 'all roles' END
FROM pg_catalog.pg_db_role_setting s, unnest(s.setconfig) AS c
WHERE split_part(c, '=', 1) = 'search_path'
  AND s.setrole IN (0, $1::pg_catalog.oid)
  AND s.setdatabase IN (0, (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()))
ORDER BY (s.setrole <> 0) DESC, (s.setdatabase <> 0) DESC
LIMIT 1`

// Read after set_config, under the statement's path. JSON preserves the order and quotes each schema name.
const effectiveSchemasSQL = `SELECT pg_catalog.array_to_json(pg_catalog.current_schemas(true))::pg_catalog.text`

func statementSearchPath(
	ctx context.Context, conn PlanConn, timeout functionTimeout, stmt *planStatement,
	version int, startup planSearchPath, monitor string,
) (planSearchPath, *funcapi.FunctionResponse) {
	var path planSearchPath
	row, err := conn.QueryRow(ctx, searchPathSQL, strconv.FormatUint(uint64(stmt.roleOID), 10))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		switch startup.source {
		case "default", "configuration file", "command line":
			path = planSearchPath{value: startup.value, source: "server " + startup.source}
		default:
			return path, funcapi.ErrorResponse(400, "cannot determine the search_path for role %q in database %q from shared defaults "+
				"(planning connection source: %s). Set search_path for the application role or database", stmt.user, stmt.database, startup.source)
		}
	case err != nil:
		return path, timeout.queryError(ctx, err, "failed to read the search_path of role %q", stmt.user)
	case len(row) != 2 || row[1] == "":
		return path, funcapi.InternalErrorResponse("the plan connection returned an incomplete search_path setting")
	default:
		path = planSearchPath{value: row[0], source: row[1]}
	}

	expanded, ok := replaceUserInSearchPath(path.value, stmt.user, monitor, version)
	if !ok {
		return path, funcapi.ErrorResponse(400, "cannot expand $user for role %q on the planning connection. "+
			"Set an explicit search_path for the application role", stmt.user)
	}
	path.value = expanded
	return path, nil
}

// PostgreSQL has already validated this identifier list. Quoted elements can contain commas or doubled
// quotes, and unquoted elements end at a comma or ASCII whitespace.
// PostgreSQL 17 added vertical tab to scanner_isspace.
const quotedPathIdentifier = `"([^"]|"")*"|`

var (
	searchPathIdentifier        = regexp.MustCompile(quotedPathIdentifier + `[^,[:space:]]+`)
	searchPathIdentifierPrePG17 = regexp.MustCompile(quotedPathIdentifier + `[^, \t\n\r\f]+`)
)

func replaceUserInSearchPath(path, role, monitor string, version int) (string, bool) {
	identifier := searchPathIdentifier
	if version < pgVersion17 {
		identifier = searchPathIdentifierPrePG17
	}
	ok := true
	expanded := identifier.ReplaceAllStringFunc(path, func(ident string) string {
		if ident != `"$user"` && !(len(ident) == len("$user") && strings.EqualFold(ident, "$user")) {
			return ident
		}
		// Even a quoted "$user" expands to the effective role on the planning connection.
		if role == "$user" && role != monitor {
			ok = false
		}
		return pgx.Identifier{role}.Sanitize()
	})
	return expanded, ok
}
