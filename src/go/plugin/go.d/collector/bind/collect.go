// SPDX-License-Identifier: GPL-3.0-or-later

package bind

import (
	"context"
	"errors"
	"fmt"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) serverStats(ctx context.Context) (*serverStats, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/server")
	if err != nil {
		return nil, fmt.Errorf("create BIND statistics request: %w", err)
	}

	var stats *serverStats
	if c.useXML {
		stats, err = readXMLStats(c.httpClient, req)
	} else {
		stats, err = readJSONStats(c.httpClient, req)
	}
	if err != nil {
		return nil, fmt.Errorf("read BIND server statistics: %w", err)
	}
	// Both formats report all opcodes even before the first DNS request.
	if _, ok := stats.OpCodes["QUERY"]; !ok {
		return nil, errors.New("BIND server statistics are missing the QUERY opcode")
	}
	return stats, ctx.Err()
}
