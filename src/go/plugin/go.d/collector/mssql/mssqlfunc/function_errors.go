// SPDX-License-Identifier: GPL-3.0-or-later

package mssqlfunc

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	mssqlDriver "github.com/microsoft/go-mssqldb"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
)

// functionTimeout is one Function's query budget together with its `functions.<option>`
// config key, so a timeout response can name the setting that controls it.
type functionTimeout struct {
	option string
	value  time.Duration
}

// contextError maps a context failure to the Function response for it, or returns nil
// when err is not a timeout or cancellation. The request reaches a handler only as a
// cancellation, so a deadline comes from the Function timeout.
func (t functionTimeout) contextError(ctx context.Context, err error) *funcapi.FunctionResponse {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return funcapi.ErrorResponse(
			504,
			"%s query timed out: the Function timeout is %s (functions.%s.timeout)",
			t.option,
			t.value,
			t.option,
		)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return funcapi.ErrorResponse(499, "query canceled")
	}
	return nil
}

func (t functionTimeout) serverInfoError(ctx context.Context, err error) *funcapi.FunctionResponse {
	if errors.Is(err, ErrNotInitialized) {
		return funcapi.UnavailableResponse(ErrNotInitialized.Error())
	}
	if response := t.contextError(ctx, err); response != nil {
		return response
	}
	return funcapi.ErrorResponse(500, "failed to detect SQL engine edition: %v", err)
}

// isPermissionError reports whether a grant or a database user is missing. For a login without a user in the database,
// the data views of Query Store return error 297, and catalog views such as sys.database_query_store_options return 916.
func isPermissionError(err error) bool {
	var sqlErr mssqlDriver.Error
	if errors.As(err, &sqlErr) {
		switch sqlErr.Number {
		case 229, 297, 916:
			return true
		}
		if permissionMessage := strings.ToLower(sqlErr.Message); permissionMessage != "" {
			if strings.Contains(permissionMessage, "view server state") ||
				strings.Contains(permissionMessage, "permission") ||
				strings.Contains(permissionMessage, "denied") {
				return true
			}
		}
	}

	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "view server state") ||
		strings.Contains(msg, "permission") ||
		strings.Contains(msg, "denied")
}

const (
	queryLoginPermission = "SELECT ORIGINAL_LOGIN(), HAS_PERMS_BY_NAME(NULL, NULL, @permission);"

	// Azure SQL Database has these permissions per database, where a user can exist without a login.
	queryUserPermission = "SELECT USER_NAME(), HAS_PERMS_BY_NAME(QUOTENAME(DB_NAME()), N'DATABASE', @permission);"
)

// refusedResponse is the answer when SQL Server refused a query, for which the login needs the permission. It asks
// whether the login has the permission before it suggests a grant: error 297 stands for a denial of the server and also
// of a database.
func (t functionTimeout) refusedResponse(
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
		if response := t.contextError(ctx, err); response != nil {
			return response
		}
		return funcapi.ErrorResponse(403, "SQL Server refused the query: %s", serverMessage(refusal))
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

func missingServerPermission(login, permission string) string {
	return fmt.Sprintf(
		"The login %s does not have the permission %s. Run as an administrator: GRANT %s TO %s;",
		login, permission, permission, quoteName(login),
	)
}

// serverStatePermission is the grant that server-wide views and Extended Events targets need.
func (s ServerInfo) serverStatePermission() string {
	if s.AzureSQLDatabase {
		return "VIEW DATABASE PERFORMANCE STATE"
	}
	if s.MajorVersion >= majorVersion2022 {
		return "VIEW SERVER PERFORMANCE STATE"
	}
	return "VIEW SERVER STATE"
}

// serverMessage returns the text of an error from SQL Server without the additions of the driver.
func serverMessage(err error) string {
	if sqlErr, ok := errors.AsType[mssqlDriver.Error](err); ok {
		return sqlErr.Message
	}
	return err.Error()
}

// sqlErrorNumber returns the number of an error from SQL Server, or zero.
func sqlErrorNumber(err error) int32 {
	var sqlErr mssqlDriver.Error
	errors.As(err, &sqlErr)
	return sqlErr.Number
}

// sqlErrorNote returns the number of an error from SQL Server as an addition to a text, or nothing.
func sqlErrorNote(err error) string {
	if number := sqlErrorNumber(err); number != 0 {
		return fmt.Sprintf(" (SQL Server error %d)", number)
	}
	return ""
}
