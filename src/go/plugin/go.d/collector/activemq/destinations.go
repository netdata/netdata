// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"slices"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/matcher"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// Jobs that use secret references log only public errors, so the messages about skipped destinations contain one.
var (
	errSameChartID = publicError("two queues or topics have the same chart ID, and only one of them gets charts")
	errOverLimit   = publicError("ActiveMQ has more queues or topics than the limit, and some of them get no charts")
)

// destinationGroup selects which queues, or which topics, have charts.
type destinationGroup struct {
	kind    string // "queue" or "topic", the value of the destination_type label
	filter  matcher.Matcher
	limit   int                            // zero means no limit
	tracked map[string]*trackedDestination // by chart key
}

// trackedDestination is a queue or topic that has charts.
type trackedDestination struct {
	name   string
	labels metrix.LabelSet
	stats  destinationStats
	seen   bool // reported in the current collection
}

// newDestinationGroup returns a group that tracks nothing yet. An empty filter accepts every name.
func newDestinationGroup(kind, filter string, limit int) (destinationGroup, error) {
	accepts := matcher.TRUE()
	if filter != "" {
		var err error
		if accepts, err = matcher.NewSimplePatternsMatcher(filter); err != nil {
			return destinationGroup{}, err
		}
	}
	return destinationGroup{
		kind:    kind,
		filter:  accepts,
		limit:   limit,
		tracked: make(map[string]*trackedDestination),
	}, nil
}

// selectMatching keeps the destinations that can have charts, and reuses the slice for them. Advisory topics carry the
// events of the broker itself, so they never have charts.
func (g *destinationGroup) selectMatching(reported []destination) []destination {
	return slices.DeleteFunc(reported, func(d destination) bool {
		return strings.Contains(d.Name, "Advisory") || !g.filter.MatchString(d.Name)
	})
}

// trackDestinations updates the tracked destinations of a group from the ones that ActiveMQ reports. A tracked
// destination keeps its charts for as long as it is reported. New ones get the free slots in the order of the page. The
// slot and the chart ID of a deleted destination are free in the next collection, when its charts are removed.
func (c *Collector) trackDestinations(group *destinationGroup, reported []destination) {
	var overLimit int

	for _, dest := range group.selectMatching(reported) {
		key := chartKey(dest.Name)

		tracked, ok := group.tracked[key]
		if !ok {
			if group.limit != 0 && len(group.tracked) >= group.limit {
				overLimit++
				continue
			}
			tracked = &trackedDestination{
				name:   dest.Name,
				labels: c.metrics.destinationLabels(group.kind, dest.Name),
			}
			group.tracked[key] = tracked
		}

		// Names such as orders.eu and orders_eu share a chart ID, so their values would add up in one chart.
		if tracked.name != dest.Name {
			c.Limit("activemq:duplicate-"+group.kind, 1, time.Hour).
				Warningf("%v: skipping %s %q, keeping %q", errSameChartID, group.kind, dest.Name, tracked.name)
			continue
		}

		tracked.stats = dest.Stats
		tracked.seen = true
	}

	group.forgetMissing()

	if overLimit > 0 {
		c.Limit("activemq:limit-"+group.kind, 1, time.Hour).
			Infof("%v: skipping %d %ss, 'max_%ss' is %d", errOverLimit, overLimit, group.kind, group.kind, group.limit)
	}
}

// forgetMissing stops tracking the destinations that ActiveMQ did not report in the current collection.
func (g *destinationGroup) forgetMissing() {
	for key, dest := range g.tracked {
		if !dest.seen {
			delete(g.tracked, key)
		}
		dest.seen = false
	}
}

// chartIDReplacer changes a destination name as the chart engine does when it builds a chart ID from it
// (chartengine/identity.go).
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", " ", "_", ".", "_")

// chartKey returns the part of a chart ID that comes from the destination name.
func chartKey(name string) string { return chartIDReplacer.Replace(name) }
