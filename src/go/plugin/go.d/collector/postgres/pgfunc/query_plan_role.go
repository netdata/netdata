// SPDX-License-Identifier: GPL-3.0-or-later

package pgfunc

import (
	"context"
	"strconv"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

type planRoleDecision string

const (
	reasonRoleCannotAssume = "its role cannot assume the monitoring role, so planning it could run its code with more privileges"
	reasonUnsafeWidening   = "plan_all_statements needs a non-superuser monitoring role without server-file access; see the setup documentation"
	reasonSwitchedMonitor  = "default planning requires the monitoring login, session role and effective role to match"
	reasonMissingPlanRole  = "the recorded statement role no longer exists or its identity is unavailable"
	reasonUnknownMonitor   = "could not establish the login, session and effective roles of the monitoring connection"
)

func (decision planRoleDecision) reason() string {
	switch decision {
	case "allowed":
		return ""
	case "denied":
		return reasonRoleCannotAssume
	case "switched":
		return reasonSwitchedMonitor
	case "unsafe":
		return reasonUnsafeWidening
	case "missing":
		return reasonMissingPlanRole
	default:
		return reasonUnknownMonitor
	}
}

// Backend activity retains the login OID recorded at startup, including after a session or effective role switch.
// A missing catalog identity leaves the LEFT JOIN to monitor empty and the decision indeterminate.
const monitorRolesCTE = `monitor AS MATERIALIZED (
  SELECT login.oid AS login_oid, sess.oid AS session_oid, eff.oid AS effective_oid
  FROM pg_catalog.pg_stat_get_activity(pg_catalog.pg_backend_pid()) AS backend
  JOIN pg_catalog.pg_roles login ON login.oid = backend.usesysid
  JOIN pg_catalog.pg_roles sess ON sess.rolname = session_user
  JOIN pg_catalog.pg_roles eff ON eff.rolname = current_user
)`

// The widening check is independent of the statement row. On an opt-in listing PostgreSQL can evaluate
// it once for all rows that need widening. MEMBER includes indirect membership regardless of SET or INHERIT.
const unsafeWideningSQL = `EXISTS (
  SELECT 1 FROM monitor a
  JOIN pg_catalog.pg_roles actor ON actor.oid IN (a.login_oid, a.session_oid, a.effective_oid)
  JOIN pg_catalog.pg_roles privileged ON privileged.rolsuper OR privileged.rolname IN
    ('pg_execute_server_program', 'pg_write_server_files', 'pg_read_server_files')
  WHERE pg_catalog.pg_has_role(actor.oid, privileged.oid, 'MEMBER')
)`

// Listing and target use the same decision. Only the decision inside the planning transaction authorizes a plan.
func planRoleDecisionSQL(version int, widen bool) string {
	privilege := "MEMBER"
	if version >= pgVersion16 {
		privilege = "SET"
	}
	otherwise := "WHEN m.login_oid <> m.session_oid OR m.login_oid <> m.effective_oid THEN 'switched' ELSE 'denied' END"
	if widen {
		otherwise = "WHEN " + unsafeWideningSQL + " THEN 'unsafe' ELSE 'allowed' END"
	}
	return `CASE WHEN m.login_oid IS NULL THEN 'unknown'
		WHEN s."user" IS NULL THEN 'missing'
		WHEN m.login_oid = m.session_oid AND m.login_oid = m.effective_oid
		  AND pg_catalog.pg_has_role(s."roleOID", m.effective_oid, '` + privilege + `') THEN 'allowed'
		` + otherwise
}

func targetRoleSQL(version int, widen bool) string {
	return "WITH " + monitorRolesCTE + " SELECT " + planRoleDecisionSQL(version, widen) + `, COALESCE(s."user"::text, '')
FROM (SELECT $1::oid AS "roleOID", (SELECT rolname FROM pg_catalog.pg_roles WHERE oid = $1::oid) AS "user") s
LEFT JOIN monitor m ON true`
}

// authorizeRole checks that the planning role may plan the recorded role's statement and returns the recorded role's
// current name.
func (s *planSession) authorizeRole(ctx context.Context, widen bool, roleOID uint32) (string, *funcapi.FunctionResponse) {
	row, err := s.conn.QueryRow(ctx, targetRoleSQL(s.startup.version, widen), strconv.FormatUint(uint64(roleOID), 10))
	if err != nil {
		return "", s.timeout.verificationError(ctx, err, "failed to verify roles on the planning connection")
	}
	if len(row) != 2 {
		return "", funcapi.UnavailableResponse("the planning connection returned an incomplete role check")
	}
	decision := planRoleDecision(row[0])
	switch decision {
	case "allowed":
		if row[1] == "" {
			return "", funcapi.UnavailableResponse("the planning connection returned no name for the authorized role")
		}
		return row[1], nil
	case "denied", "switched", "missing":
		return "", funcapi.ErrorResponse(400, "Netdata does not explain this statement: %s", decision.reason())
	case "unsafe":
		return "", funcapi.ErrorResponse(503, "refusing to plan: %s. Check the monitoring login, session and effective roles", reasonUnsafeWidening)
	default:
		return "", funcapi.UnavailableResponse(reasonUnknownMonitor)
	}
}
