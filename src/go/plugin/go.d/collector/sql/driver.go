// SPDX-License-Identifier: GPL-3.0-or-later

package sql

import (
	_ "github.com/sijms/go-ora/v2" // openOracle opens it by name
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
