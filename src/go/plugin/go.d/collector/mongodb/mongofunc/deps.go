// SPDX-License-Identifier: GPL-3.0-or-later

package mongofunc

import (
	"context"

	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Deps is what the Function handlers need from the running job. The collector owns the client.
type Deps interface {
	// ListDatabaseNames returns the databases the job monitors.
	ListDatabaseNames(ctx context.Context) ([]string, error)
	// Database returns nil while the job has no client.
	Database(name string) *mongo.Database
	Debugf(format string, args ...any)
}
