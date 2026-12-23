// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"context"
	"slices"
)

// check succeeds when Icecast reports a source that can have a chart.
func (c *Collector) check(ctx context.Context) error {
	sources, err := c.fetchSources(ctx)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(sources, func(s sourceStats) bool { return s.Name != "" }) {
		return publicError(errNoNamedSources)
	}
	return nil
}

func (c *Collector) collect(ctx context.Context) error {
	sources, err := c.fetchSources(ctx)
	if err != nil {
		return err
	}

	for _, stats := range sources {
		if stats.Name == "" {
			continue
		}
		if src := c.trackSource(string(stats.Name)); src != nil {
			c.listeners.Observe(float64(stats.Listeners), src.labels)
		}
	}
	c.forgetMissingSources()

	return nil
}
