// SPDX-License-Identifier: GPL-3.0-or-later

package tomcat

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) queryServerStatus(ctx context.Context) (*serverStatusResponse, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/manager/status")
	if err != nil {
		return nil, fmt.Errorf("create Tomcat status request: %w", err)
	}
	req.URL.RawQuery = "XML=true"

	var status serverStatusResponse
	if err := web.DoHTTP(c.httpClient).RequestXML(req, &status); err != nil {
		return nil, err
	}
	if len(status.Connectors) == 0 {
		return nil, errors.New("Tomcat server status contains no connectors")
	}
	if err := status.normalizeNames(); err != nil {
		return nil, err
	}

	return &status, nil
}

// After wire sanitization, chartengine/identity.go replaces spaces and dots in instance IDs.
// Reject ambiguous snapshots before the planner can sum unrelated measurements.
var chartIDReplacer = strings.NewReplacer(" ", "_", ".", "_")

func (s *serverStatusResponse) normalizeNames() error {
	seen := make(map[string]string)
	for i := range s.Connectors {
		conn := &s.Connectors[i]
		conn.Name = netdataapi.SanitizeWireValue(strings.Trim(conn.Name, `"`))
		id := chartIDReplacer.Replace(conn.Name)
		if other, ok := seen[id]; ok {
			return fmt.Errorf("Tomcat connectors share a chart ID: %q and %q", other, conn.Name)
		}
		seen[id] = conn.Name
	}

	clear(seen)
	for i := range s.JVM.MemoryPools {
		pool := &s.JVM.MemoryPools[i]
		pool.Name = netdataapi.SanitizeWireValue(pool.Name)
		id := chartIDReplacer.Replace(pool.Name)
		if other, ok := seen[id]; ok {
			return fmt.Errorf("Tomcat memory pools share a chart ID: %q and %q", other, pool.Name)
		}
		seen[id] = pool.Name
	}
	return nil
}
