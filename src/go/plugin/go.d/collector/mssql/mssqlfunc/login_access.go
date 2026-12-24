// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// The texts below name the login and end with the statement that helps. SQL Server sends the same error, 297, when the
// login has no permission on the server and when a database denies it, so Netdata asks what the login lacks.

func missingServerPermission(login, permission string) string {
	return fmt.Sprintf(
		"The login %s does not have the permission %s. Run as an administrator: GRANT %s TO %s;",
		login, permission, permission, quoteName(login),
	)
}

func missingDatabaseAccess(login, function string) missingReason {
	return missingReason{
		text: fmt.Sprintf(
			"The login %[1]s has no access to %[2]s. %[3]s reads its data inside each database. "+
				"Run as an administrator: GRANT CONNECT ANY DATABASE TO %[4]s; "+
				"or in each database: CREATE USER %[4]s FOR LOGIN %[4]s;",
			login, databasesMark, function, quoteName(login),
		),
		refused: true,
	}
}

// closedOnReplica is for a login that may not connect to every database. It covers two causes, because SQL Server does
// not tell them apart before a read, and it would record that read as an error.
func closedOnReplica(login string) missingReason {
	return missingReason{
		text: fmt.Sprintf(
			"No data from databases on an availability replica: %s. "+
				"Either the replica does not allow reads, or the login %s has no access. "+
				"To give it access, run as an administrator: GRANT CONNECT ANY DATABASE TO %s;",
			namesMark, login, quoteName(login),
		),
		refused: true,
	}
}

func deniedInDatabase(login, permission string) missingReason {
	return missingReason{
		text: fmt.Sprintf(
			"The login %s is denied %s in %s. Run in %s as an administrator: GRANT %s TO %s;",
			login, permission, namesMark, thereMark, permission, quoteName(login),
		),
		refused: true,
	}
}

const (
	queryLoginPermission = "SELECT ORIGINAL_LOGIN(), HAS_PERMS_BY_NAME(NULL, NULL, @permission);"

	// Azure SQL Database has these permissions per database, where a user can exist without a login.
	queryUserPermission = "SELECT USER_NAME(), HAS_PERMS_BY_NAME(QUOTENAME(DB_NAME()), N'DATABASE', @permission);"
)

// refusedResponse is the answer when SQL Server refused a query, for which the login needs the permission.
func refusedResponse(
	ctx context.Context,
	db Queryer,
	server ServerInfo,
	permission string,
	refusal error,
) *funcapi.FunctionResponse {
	query := queryLoginPermission
	if server.AzureSQLDatabase {
		query = queryUserPermission
	}
	var login string
	var granted bool
	err := db.QueryRowContext(ctx, query, sql.Named("permission", permission)).Scan(&login, &granted)
	switch {
	case err != nil:
		return funcapi.ErrorResponse(403, "The monitoring login does not have the permission %s.", permission)
	case granted:
		return funcapi.ErrorResponse(
			403,
			"SQL Server refused the query of the login %s: %s",
			login,
			serverMessage(refusal),
		)
	default:
		return funcapi.ErrorResponse(403, "%s", missingServerPermission(login, permission))
	}
}

// serverMessage returns the text of an error from SQL Server without the additions of the driver.
func serverMessage(err error) string {
	if sqlErr, ok := errors.AsType[mssqlDriver.Error](err); ok {
		return sqlErr.Message
	}
	return err.Error()
}
