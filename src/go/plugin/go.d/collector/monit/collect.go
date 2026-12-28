// SPDX-License-Identifier: GPL-3.0-or-later

package monit

import (
	"context"
	"strings"
	"time"
)

func (c *Collector) collect(ctx context.Context) error {
	status, err := c.fetchStatus(ctx)
	if err != nil {
		return err
	}

	c.services = c.selectServices(status.Services)
	c.metrics.write(status.Server, c.services)

	return nil
}

// chartKey tells the service charts apart: checks with equal keys share a chart ID.
type chartKey struct {
	typeName string
	name     string
}

// chartIDReplacer changes a service name as chartengine does when it builds a chart ID from it.
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func (s *serviceCheck) chartKey() chartKey {
	return chartKey{
		typeName: s.typeName(),
		name:     chartIDReplacer.Replace(s.Name),
	}
}

// selectServices picks one service check for each chart. Checks such as app.one and app_one share a chart ID, so their
// statuses would add up in one chart. The check that has the chart keeps it for as long as Monit reports the check, even
// when Monit changes the order of the services.
func (c *Collector) selectServices(services []serviceCheck) map[chartKey]*serviceCheck {
	selected := make(map[chartKey]*serviceCheck, len(services))
	for i := range services {
		svc := &services[i]
		key := svc.chartKey()

		other, taken := selected[key]
		if !taken {
			selected[key] = svc
			continue
		}

		kept, skipped := other, svc
		if prev, ok := c.services[key]; ok && prev.Name == svc.Name {
			kept, skipped = svc, other
		}
		selected[key] = kept
		c.Limit("monit:duplicate-service:"+skipped.Name, 1, time.Hour).
			Warningf("skipping service check %q: its chart ID is taken by %q", skipped.Name, kept.Name)
	}
	return selected
}
