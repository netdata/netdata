// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SQL Server uses error 297 for both server and database denials.
// Check effective access before suggesting a grant.

func missingDatabaseAccess(login, function string) missingReason {
	return missingReason{
		text: fmt.Sprintf(
			"The login %[1]s has no access to %[2]s. %[3]s reads its data inside each database. "+
				"Check for DENY CONNECT first. If the login needs access, run as an administrator: "+
				"GRANT CONNECT ANY DATABASE TO %[4]s; or for a new user in each database: CREATE USER %[4]s FOR LOGIN %[4]s;",
			login, databasesMark, function, quoteName(login),
		),
		refused: true,
	}
}

// Membership in an availability group does not say whether the replica
// accepts reads. Even on a primary a database denial overrides the server grant.
func closedOnReplica(login string, connectsToAny bool) missingReason {
	reason := missingReason{text: fmt.Sprintf(
		"No data from databases on an availability replica: %s. "+
			"Check whether the replica allows reads and whether the login %s has a DENY CONNECT.",
		namesMark, login,
	)}
	if !connectsToAny {
		reason.refused = true
		reason.text += " If the login needs access, run as an administrator: GRANT CONNECT ANY DATABASE TO " + quoteName(login) + ";"
	}
	return reason
}

func restrictedConnect(login string) missingReason {
	return missingReason{
		text:    fmt.Sprintf("The login %s cannot open %s despite CONNECT ANY DATABASE. Check for DENY CONNECT on the database user or its roles.", login, databasesMark),
		refused: true,
	}
}

// A server login can map to a differently named user in each database. Only a
// direct DENY on that user can be replaced by a GRANT to the user.
func (d databaseState) denial(ctx context.Context, db Queryer) (missingReason, error) {
	const query = `
SELECT u.name
FROM %[1]ssys.database_principals u
JOIN %[1]ssys.database_permissions p ON p.grantee_principal_id = u.principal_id
WHERE u.sid = SUSER_SID() AND u.type IN ('S','U','E')
  AND p.class = 0 AND p.state = 'D' AND p.permission_name = @permission;`
	var user string
	err := db.QueryRowContext(ctx, fmt.Sprintf(query, databasePrefix(d.name)), sql.Named("permission", d.lacks.String)).Scan(&user)
	if err == nil {
		return deniedInDatabase(d.login, user, d.lacks.String), nil
	}
	if ctx.Err() != nil {
		return missingReason{}, ctx.Err()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return missingReason{}, err
	}
	return d.missingPermission(), nil
}

// Metadata visibility, role membership or a concurrent access change can hide the cause.
func (d databaseState) missingPermission() missingReason {
	return missingReason{
		text:    fmt.Sprintf("The login %s lacks %s in %s. Check permissions and denials on the mapped database user and its roles.", d.login, d.lacks.String, namesMark),
		refused: true,
	}
}

func deniedInDatabase(login, user, permission string) missingReason {
	return missingReason{
		text: fmt.Sprintf("The login %s is denied %s in %s. Run in %s as an administrator: GRANT %s TO %s;",
			login, permission, namesMark, thereMark, permission, quoteName(user)),
		refused: true,
	}
}
