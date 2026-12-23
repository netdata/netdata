// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
)

// trackedSource is a source that has a chart.
type trackedSource struct {
	name   string
	labels metrix.LabelSet
	seen   bool // reported in the current collection
}

// trackSource returns the tracked source of a name, and starts tracking a source seen for the first time. Sources with
// names such as radio.one and radio_one share a chart ID, so their listeners would add up in one chart. The source
// tracked first keeps the chart for as long as Icecast reports it, and trackSource returns nil for the other one.
func (c *Collector) trackSource(name string) *trackedSource {
	key := sourceChartKey(name)

	src, ok := c.sources[key]
	if !ok {
		src = &trackedSource{
			name:   name,
			labels: c.meter.LabelSet(metrix.Label{Key: "source", Value: name}),
		}
		c.sources[key] = src
	}

	if src.name != name {
		c.Limit("icecast:duplicate-source", 1, time.Hour).
			Warningf("skipping source %q: its chart ID is taken by %q", name, src.name)
		return nil
	}

	src.seen = true
	return src
}

// forgetMissingSources stops tracking the sources that Icecast did not report in the current collection.
func (c *Collector) forgetMissingSources() {
	for key, src := range c.sources {
		if !src.seen {
			delete(c.sources, key)
		}
		src.seen = false
	}
}

// chartIDReplacer changes a source name as the chart engine does when it builds a chart ID from it
// (chartengine/identity.go).
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

// sourceChartKey returns the part of the published chart ID that comes from the source name. Before a chart ID is
// published, whitespace is trimmed from its end and line breaks become spaces (chartemit/netdata.go).
func sourceChartKey(name string) string {
	key := strings.TrimRightFunc(chartIDReplacer.Replace(name), unicode.IsSpace)
	return netdataapi.SanitizeWireValue(key)
}
