// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"strings"
	"time"
	"unicode"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

type metrics struct {
	meter            metrix.SnapshotMeter
	jobs             metrix.SnapshotMeasureSetGauge
	priority         metrix.SnapshotMeasureSetGauge
	functionStatus   metrix.SnapshotMeasureSetGauge
	functionPriority metrix.SnapshotMeasureSetGauge
	owners           map[string]*functionOwner
}

func newMetrics(meter metrix.SnapshotMeter) metrics {
	priorities := measureFields("high", "normal", "low")
	return metrics{
		meter:    meter,
		jobs:     meter.MeasureSetGauge("jobs", measureFields("running", "waiting")),
		priority: meter.MeasureSetGauge("priority", priorities),
		functionStatus: meter.MeasureSetGauge(
			"function",
			measureFields("jobs_running", "jobs_waiting", "workers_available"),
		),
		functionPriority: meter.MeasureSetGauge("function_priority", priorities),
		owners:           make(map[string]*functionOwner),
	}
}

func measureFields(names ...string) metrix.InstrumentOption {
	fields := make([]metrix.MeasureFieldSpec, len(names))
	for i, name := range names {
		fields[i].Name = name
	}
	return metrix.WithMeasureSetFields(fields...)
}

type functionOwner struct {
	name      string
	labels    []metrix.LabelSet
	candidate string // first name in this poll, unless the previous owner is still present
}

// Match chartengine's instance suffix so functions like a.b and a_b never add
// their readings together. Their counts still contribute to the server totals.
var functionID = strings.NewReplacer("\\", "_", "'", "", ".", "_")

func (c *Collector) bindFunctions(stats serverStats) {
	owners := c.metrics.owners
	// Both commands must agree on the owner even when they list functions in different orders.
	for _, rows := range [][]functionRow{stats.status, stats.priority} {
		for i := range rows {
			name := rows[i].name
			key := functionID.Replace(functionLabel(name))
			owner := owners[key]
			if owner == nil {
				owner = &functionOwner{}
				owners[key] = owner
			}
			rows[i].owner = owner
			if owner.candidate != "" && owner.candidate != name {
				c.Limit("gearman:duplicate-function", 1, time.Hour).Warningf(
					"functions %q and %q share a chart ID, reporting only the first discovered", owner.candidate, name)
			}
			if owner.candidate == "" || owner.name == name {
				owner.candidate = name
			}
		}
	}

	for key, owner := range owners {
		if owner.candidate == "" {
			delete(owners, key)
			continue
		}
		if owner.name != owner.candidate {
			owner.name = owner.candidate
			label := metrix.Label{
				Key:   "function_name",
				Value: functionLabel(owner.name),
			}
			owner.labels = []metrix.LabelSet{c.metrics.meter.LabelSet(label)}
		}
		owner.candidate = ""
	}
}

func functionLabel(name string) string {
	if strings.IndexFunc(name, unicode.IsSpace) < 0 {
		return name
	}
	words := strings.Fields(name)
	if len(words) == 0 {
		return "_"
	}
	return strings.Join(words, "_")
}
