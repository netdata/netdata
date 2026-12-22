// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/net/html/charset"

	"github.com/netdata/netdata/go/plugins/pkg/web"
)

func (c *Collector) readStatus(ctx context.Context) (*statusServer, error) {
	req, err := web.NewHTTPRequestWithPath(ctx, c.RequestConfig, "/_status")
	if err != nil {
		return nil, fmt.Errorf("create Monit status request: %w", err)
	}
	req.URL.RawQuery = "format=xml&level=full"

	var status monitStatus
	if err := web.DoHTTP(c.httpClient).RequestXML(req, &status, func(d *xml.Decoder) {
		d.CharsetReader = charset.NewReaderLabel
	}); err != nil {
		return nil, fmt.Errorf("fetch Monit status: %w", err)
	}
	if status.Server == nil {
		return nil, errors.New("invalid Monit status response: missing server data")
	}

	c.services = c.selectServices(&status)
	return status.Server, nil
}

type serviceKey struct {
	typ  string
	name string
}

// Match chartengine's instance suffix so checks like app.one and app_one cannot add their states together.
var chartNameReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func (c *Collector) selectServices(status *monitStatus) map[serviceKey]serviceReading {
	selected := make(map[serviceKey]serviceReading, len(status.Services))
	for i := range status.Services {
		svc := &status.Services[i]
		key := serviceKey{
			typ:  svc.svcType(),
			name: chartNameReplacer.Replace(svc.Name),
		}
		if key.name == "" {
			key.name = "empty"
		}

		prev, known := c.services[key]
		if other, ok := selected[key]; ok && other.name != svc.Name {
			c.Limit("monit:duplicate-service", 1, time.Hour).Warningf(
				"service checks %q and %q share a chart ID, reporting only the first discovered", other.name, svc.Name)
			// Keep the original check even when Monit changes the order of its response.
			if !known || prev.name != svc.Name {
				continue
			}
		}

		if !known || prev.name != svc.Name || prev.hostname != status.Server.LocalHostname {
			prev = c.metrics.newService(status.Server.LocalHostname, key.typ, svc.Name)
		}
		prev.state = svc.status()
		selected[key] = prev
	}
	return selected
}
