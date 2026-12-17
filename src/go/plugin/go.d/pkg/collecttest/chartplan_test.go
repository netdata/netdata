// SPDX-License-Identifier: GPL-3.0-or-later

package collecttest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
)

type testChartCollector struct {
	testScalarCollector
	template string
}

func (c testChartCollector) ChartTemplateYAML() string { return c.template }

func newTestChartCollector(collect func(m metrix.SnapshotMeter) error) testChartCollector {
	store := metrix.NewCollectorStore()
	return testChartCollector{
		testScalarCollector: testScalarCollector{
			store: store,
			collectFn: func(context.Context) error {
				return collect(store.Write().SnapshotMeter(""))
			},
		},
		template: `
version: v1
context_namespace: test
groups:
  - family: Root
    metrics: [load]
    charts:
      - title: Load
        context: load
        units: "1"
        instances:
          by_labels: [name]
        dimensions:
          - selector: load
            name: load
`,
	}
}

func TestCollectPlan(t *testing.T) {
	var names []string
	var value float64
	c := newTestChartCollector(func(m metrix.SnapshotMeter) error {
		for _, name := range names {
			m.WithLabels(metrix.Label{
				Key:   "name",
				Value: name,
			}).Gauge("load").Observe(value)
		}
		return nil
	})
	engine := NewChartEngine(t, c)

	type changes struct {
		created []string
		updated map[string]float64
	}
	collect := func() changes {
		t.Helper()
		var got changes
		for _, action := range CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				got.created = append(got.created, a.ChartID)
			case chartengine.UpdateChartAction:
				if got.updated == nil {
					got.updated = make(map[string]float64)
				}
				got.updated[a.ChartID] = a.Values[0].Float64
			}
		}
		return got
	}

	names, value = []string{"a"}, 1
	assert.Equal(t, changes{
		created: []string{"test_load_a"},
		updated: map[string]float64{"test_load_a": 1},
	}, collect())

	// The engine keeps the committed chart: the next cycle creates only the new one.
	names, value = []string{"a", "b"}, 2
	assert.Equal(t, changes{
		created: []string{"test_load_b"},
		updated: map[string]float64{"test_load_a": 2, "test_load_b": 2},
	}, collect())
}

func TestCollectPlan_FailsWithTheCycle(t *testing.T) {
	tests := map[string]func(m metrix.SnapshotMeter) error{
		"collect error": func(metrix.SnapshotMeter) error { return errors.New("boom") },
		"commit error": func(m metrix.SnapshotMeter) error {
			// One host with two different names cannot be committed.
			m.WithHostScope(metrix.HostScope{
				ScopeKey: "host",
				GUID:     "guid",
				Hostname: "a",
			}).Gauge("load").Observe(1)
			m.WithHostScope(metrix.HostScope{
				ScopeKey: "host",
				GUID:     "guid",
				Hostname: "b",
			}).Gauge("other").Observe(1)
			return nil
		},
	}
	for name, collect := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestChartCollector(collect)
			probe := runProbe(t, func(t testing.TB) { CollectPlan(t, c, NewChartEngine(t, c)) })
			require.True(t, probe.failed)
		})
	}
}

func TestNewChartEngine_FailsOnInvalidTemplate(t *testing.T) {
	c := newTestChartCollector(nil)
	c.template = "version: v1\ngroups: []\n"
	probe := runProbe(t, func(t testing.TB) { NewChartEngine(t, c) })
	require.True(t, probe.failed)
}
