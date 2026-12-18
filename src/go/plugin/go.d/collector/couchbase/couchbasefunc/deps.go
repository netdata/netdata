// SPDX-License-Identifier: GPL-3.0-or-later

package couchbasefunc

import "context"

// Deps defines the dependency surface required by the Function handlers.
type Deps interface {
	// Query sends a N1QL statement to the Query service of the cluster and decodes its JSON reply into dest. A reply
	// with an error status returns an error with the reason that the service gives.
	Query(ctx context.Context, statement string, dest any) error
}
