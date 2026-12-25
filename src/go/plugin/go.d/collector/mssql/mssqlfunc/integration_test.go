// SPDX-License-Identifier: GPL-3.0-or-later

//go:build integration

package mssqlfunc

import (
	"os"
	"strings"
	"testing"

	_ "github.com/microsoft/go-mssqldb"
	"github.com/stretchr/testify/require"
)

func getDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("MSSQL_DSN")
	if dsn == "" {
		t.Skip("MSSQL_DSN environment variable not set")
	}
	// Tests put a login with few rights into the URL. With an ODBC string they would keep its login and prove nothing.
	require.True(t, strings.HasPrefix(dsn, "sqlserver://"), "MSSQL_DSN is not a sqlserver:// URL")
	return dsn
}
