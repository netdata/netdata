// SPDX-License-Identifier: GPL-3.0-or-later

package icecast

import (
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/pkg/netdataapi"
)

type trackedSource struct {
	name   string
	labels metrix.LabelSet
	seen   bool
}

var sourceIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

// chartengine omits blank suffixes. chartemit trims the whole ID, so only
// trailing whitespace in a nonblank suffix is trimmed before wire sanitization.
func sourceChartKey(name string) string {
	suffix := strings.TrimRightFunc(sourceIDReplacer.Replace(name), unicode.IsSpace)
	if suffix == "" {
		return ""
	}
	return netdataapi.SanitizeWireValue("_" + suffix)
}

// Keep the first source until it disappears, even if Icecast changes the order.
func (c *Collector) trackSource(name string) *trackedSource {
	key := sourceChartKey(name)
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
