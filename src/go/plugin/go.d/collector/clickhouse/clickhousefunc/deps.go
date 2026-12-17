// SPDX-License-Identifier: GPL-3.0-or-later

package clickhousefunc

import "context"

// Deps defines the dependency surface required by the Function handlers.
type Deps interface {
	// QueryJSON runs a SELECT without a FORMAT clause and decodes its JSON result into dest.
	QueryJSON(ctx context.Context, query string, dest any) error
}
