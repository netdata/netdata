// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
)

// function is a function that Gearman lists.
type function struct {
	name     string // as Gearman reports it
	chartKey string
	labels   metrix.LabelSet
}

// updateFunctions follows the functions that Gearman lists and chooses the ones that have charts. Functions such as
// app.one and app_one have the same chart IDs, so their readings would add up in the same charts. The function found
// first has the charts until Gearman stops listing it. Another one then takes them over.
func (c *Collector) updateFunctions(stats *serverStats) {
	names := stats.functionNames()

	listed := make(map[string]bool, len(names))
	for _, name := range names {
		listed[name] = true
	}
	for name, fn := range c.functions {
		if listed[name] {
			continue
		}
		delete(c.functions, name)
		if c.chartOwners[fn.chartKey] == fn {
			delete(c.chartOwners, fn.chartKey)
		}
	}

	var skipped, owner *function // an example for the warning
	for _, name := range names {
		fn, ok := c.functions[name]
		if !ok {
			fn = &function{
				name:     name,
				chartKey: functionChartKey(name),
				labels:   c.functionMetrics.labels(name),
			}
			c.functions[name] = fn
		}

		switch c.chartOwners[fn.chartKey] {
		case fn:
		case nil:
			c.chartOwners[fn.chartKey] = fn
		default:
			skipped, owner = fn, c.chartOwners[fn.chartKey]
		}
	}

	if skipped != nil {
		c.Limit("gearman:duplicate-function", 1, time.Hour).Warningf(
			"functions without charts because their chart IDs are taken: %d, for example %q (taken by %q)",
			len(c.functions)-len(c.chartOwners), skipped.name, owner.name,
		)
	}
}

// chartedFunctionLabels returns the labels of a listed function, or false when another function has its charts.
func (c *Collector) chartedFunctionLabels(name string) (metrix.LabelSet, bool) {
	fn := c.functions[name]
	if c.chartOwners[fn.chartKey] != fn {
		return metrix.LabelSet{}, false
	}
	return fn.labels, true
}

// functionNames returns the names in both replies. Most of them are there twice.
func (s *serverStats) functionNames() []string {
	names := make([]string, 0, len(s.status)+len(s.priorityStatus))
	for _, fn := range s.status {
		names = append(names, fn.name)
	}
	for _, fn := range s.priorityStatus {
		names = append(names, fn.name)
	}
	return names
}

// chartIDReplacer does what the chart engine does with a label value in a chart ID. functionLabel has already replaced
// the spaces.
var chartIDReplacer = strings.NewReplacer("\\", "_", "'", "", ".", "_")

// functionChartKey returns the part of the chart IDs that tells functions apart.
func functionChartKey(name string) string {
	return chartIDReplacer.Replace(functionLabel(name))
}

// functionLabel returns the function_name label: the words of the name joined with underscores.
func functionLabel(name string) string {
	words := strings.Fields(name)
	if len(words) == 0 {
		return "_"
	}
	return strings.Join(words, "_")
}
