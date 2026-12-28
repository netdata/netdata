// SPDX-License-Identifier: GPL-3.0-or-later

package phpfpm

import (
	"context"
)

// statusClient requests the status page of one PHP-FPM pool.
type statusClient interface {
	fetchStatus(ctx context.Context) (*poolStatus, error)
	closeIdleConnections()
}

func newStatusClient(ctx context.Context, cfg Config) (statusClient, error) {
	switch {
	case cfg.Socket != "":
		return newFastCGIClient("unix", cfg.Socket, cfg.FcgiPath, cfg.Timeout.Duration()), nil
	case cfg.Address != "":
		return newFastCGIClient("tcp", cfg.Address, cfg.FcgiPath, cfg.Timeout.Duration()), nil
	default:
		return newHTTPClient(ctx, cfg.HTTPConfig)
	}
}
