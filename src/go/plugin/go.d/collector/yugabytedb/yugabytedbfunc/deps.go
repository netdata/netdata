// SPDX-License-Identifier: GPL-3.0-or-later

package yugabytedbfunc

import (
	"context"
	"database/sql"
	"errors"
)

// ErrDSNNotSet is what Deps.OpenDB returns for a job without a DSN.
var ErrDSNNotSet = errors.New("SQL DSN is not set")

// Deps defines the dependency surface required by the Function handlers.
type Deps interface {
	// OpenDB returns a connected pool. The Functions own it and close it on cleanup.
	OpenDB(ctx context.Context) (*sql.DB, error)
}
