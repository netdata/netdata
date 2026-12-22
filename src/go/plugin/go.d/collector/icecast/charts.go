// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type trackedSource struct {
	name   string
	labels metrix.LabelSet
	seen   bool
}

// Match chartengine's instance suffix so names like "radio.one" and "radio_one"
// never contribute to the same listener count. The first source keeps its chart
// until it disappears, even if Icecast changes the order of the sources.
var sourceChartKey = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

func (c *Collector) trackSource(name string) *trackedSource {
	key := sourceChartKey.Replace(name)
	if src := c.sources[key]; src != nil {
		if src.name != name {
			c.Limit("icecast:duplicate-source", 1, time.Hour).
				Warningf("skipping source %q: its chart ID is taken by %q", name, src.name)
			return nil
		}
		return src
	}

	src := &trackedSource{
		name:   name,
		labels: c.meter.LabelSet(metrix.Label{Key: "source", Value: name}),
	}
	c.sources[key] = src
	return src
}
