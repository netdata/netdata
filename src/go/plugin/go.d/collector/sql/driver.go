// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "github.com/microsoft/go-mssqldb"
	_ "github.com/microsoft/go-mssqldb/azuread"
	_ "github.com/sijms/go-ora/v2"
)

// The driver option takes the names under which the drivers register with database/sql.
const (
	driverMySQL     = "mysql"
	driverPostgres  = "pgx"
	driverOracle    = "oracle"
	driverSQLServer = "sqlserver"
	driverAzureSQL  = "azuresql"
)

var (
	supportedDrivers = []string{driverMySQL, driverPostgres, driverOracle, driverSQLServer, driverAzureSQL}
	cloudAuthDrivers = []string{driverPostgres, driverSQLServer, driverAzureSQL}
)
