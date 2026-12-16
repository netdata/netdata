// SPDX-License-Identifier: GPL-3.0-or-later

package redis

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

// Servers leave empty databases and, after CONFIG RESETSTAT, unused commands out of INFO. Their dimensions stay, with
// gaps, until they are back.
func TestCollector_ChartsHaveGaps(t *testing.T) {
	const server = "redis_version:7.4.0\n"
	const stats = "# Commandstats\ncmdstat_config|get:calls=2,usec=8,usec_per_call=4.00\n" +
		"# Keyspace\ndb2:keys=5,expires=1\n"

	client := newMockClient(server + stats)
	c := newTestCollector(client)
	c.PingSamples = 0

	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(c.ChartTemplateYAML()), 1))

	want := map[string][]string{
		"redis_commands_calls":        {"CONFIG|GET"},
		"redis_commands_usec":         {"CONFIG|GET"},
		"redis_commands_usec_per_sec": {"CONFIG|GET"},
		"redis_database_keys":         {"db2"},
		"redis_database_expires_keys": {"db2"},
	}
	plan := collectPlan(t, c, engine)
	assert.Equal(t, want, collectedDimensions(plan))
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			assert.Empty(t, create.Labels, "the command or database names a dimension, not the chart")
		}
	}

	client.info["all"] = server
	// Longer than the metric store keeps a series and a chart lives without one by default.
	for range 25 {
		plan = collectPlan(t, c, engine)
		assertNoChartChanges(t, plan)
		assert.Empty(t, collectedDimensions(plan))
	}

	client.info["all"] = server + stats
	plan = collectPlan(t, c, engine)
	assertNoChartChanges(t, plan)
	assert.Equal(t, want, collectedDimensions(plan))
}

func collectPlan(t *testing.T, c *Collector, engine *chartengine.Engine) chartengine.Plan {
	t.Helper()
	collectMetrics(t, c)

	attempt, err := engine.PreparePlan(c.MetricStore().Read(metrix.ReadRaw(), metrix.ReadFlatten()))
	require.NoError(t, err)
	plan := attempt.Plan()
	require.NoError(t, attempt.Commit())
	return plan
}

// collectedDimensions returns the dimensions with a value, by chart.
func collectedDimensions(plan chartengine.Plan) map[string][]string {
	dimensions := make(map[string][]string)
	for _, action := range plan.Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		if !ok {
			continue
		}
		for _, value := range update.Values {
			if !value.IsEmpty {
				dimensions[update.ChartID] = append(dimensions[update.ChartID], value.Name)
			}
		}
	}
	return dimensions
}

func assertNoChartChanges(t *testing.T, plan chartengine.Plan) {
	t.Helper()
	for _, action := range plan.Actions {
		_, ok := action.(chartengine.UpdateChartAction)
		assert.Truef(t, ok, "unexpected %T", action)
	}
}
