// SPDX-License-Identifier: GPL-3.0-or-later

package oracledb

import (
	"database/sql"
	"fmt"
	"time"

	_ "github.com/sijms/go-ora/v2" // registers the "oracle" driver that openDB opens
)

// openDB creates the job's connection pool. It does not connect: the first ping or query does.
func openDB(dsn string) (*sql.DB, error) {
	db, err := sql.Open("oracle", dsn)
	if err != nil {
		return nil, fmt.Errorf("open Oracle connection pool: %w", err)
	}
	db.SetConnMaxLifetime(10 * time.Minute)
	return db, nil
}
