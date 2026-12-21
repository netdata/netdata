// SPDX-License-Identifier: GPL-3.0-or-later

package elasticsearchfunc

import (
	"context"
	"net/url"
)

// Deps defines the dependency surface required by the Function handlers.
type Deps interface {
	// GetJSON sends a GET of path, relative to the job URL, with query to the cluster and decodes the JSON reply
	// into dest.
	GetJSON(ctx context.Context, path string, query url.Values, dest any) error
}
