// SPDX-License-Identifier: GPL-3.0-or-later

package dockerhub

import (
	"github.com/netdata/netdata/go/plugins/pkg/web"
)

type repositoryTarget struct {
	name    string
	url     string
	metrics repositoryMetrics
}

func (c *Collector) initTargets() error {
	base, err := web.ParseURL(c.URL)
	if err != nil {
		return err
	}

	// A job's repository list is fixed. Bind each endpoint and its labels once.
	meter := c.store.Write().SnapshotMeter("")
	c.targets = make([]repositoryTarget, len(c.Repositories))
	for i, name := range c.Repositories {
		c.targets[i] = repositoryTarget{
			name:    name,
			url:     base.JoinPath(name).String(),
			metrics: newRepositoryMetrics(meter, name),
		}
	}
	return nil
}
