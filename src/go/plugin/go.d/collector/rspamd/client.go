// SPDX-License-Identifier: GPL-3.0-or-later

package rspamd

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/netdata/netdata/go/plugins/pkg/web"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
)

// urlPathStat is the statistics endpoint of the Rspamd controller worker (https://docs.rspamd.com/developers/protocol/).
const urlPathStat = "/stat"

var errNotRspamd = errors.New("the response has no Rspamd statistics")

func (c *Collector) fetchStats(ctx context.Context) (*statResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, urlPathStat)
	if err != nil {
		return nil, fmt.Errorf("create statistics request: %w", err)
	}

	var stats statResponse
	if err := web.DoHTTP(c.httpClient).RequestJSON(req, &stats); err != nil {
		return nil, explainStatusCode(err)
	}
	if stats.Scanned == nil || stats.Learned == nil {
		return nil, dyncfg.NewPublicError(errNotRspamd.Error(), errNotRspamd)
	}
	return &stats, nil
}

// explainStatusCode adds a public message to the status codes with a known cause. A job that uses secret references
// logs only this message; other jobs also log the request.
func explainStatusCode(err error) error {
	var message string
	switch {
	case web.IsStatusCode(err, http.StatusUnauthorized), web.IsStatusCode(err, http.StatusForbidden):
		// Rspamd before 3.3 answers with 403. A missing password gets the same code as a wrong one.
		message = "Rspamd, or a proxy in front of it, denied access; check the password"
	case web.IsStatusCode(err, http.StatusTooManyRequests):
		message = "Rspamd rejects all passwords from this address for now, because too many were wrong"
	default:
		return err
	}
	return fmt.Errorf("%w: %v", dyncfg.NewPublicError(message, err), err)
}
