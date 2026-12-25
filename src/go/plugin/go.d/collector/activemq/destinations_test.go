// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_MonitoredDestinations(t *testing.T) {
	var many []string
	for i := range 60 {
		many = append(many, fmt.Sprintf("orders.%02d", i))
	}

	tests := map[string]struct {
		prepare    func(*Collector)
		queues     []string
		topics     []string
		wantQueues []string
		wantTopics []string
	}{
		"all except advisory destinations": {
			queues:     []string{"orders", "ActiveMQ.Advisory.Queue"},
			topics:     []string{"ActiveMQ.Advisory.MasterBroker", "orders"},
			wantQueues: []string{"orders"},
			wantTopics: []string{"orders"},
		},
		"filters": {
			prepare:    func(c *Collector) { c.QueuesFilter, c.TopicsFilter = "!*.test orders.*", "prices" },
			queues:     []string{"orders.eu", "orders.test", "invoices"},
			topics:     []string{"prices", "prices.eu"},
			wantQueues: []string{"orders.eu"},
			wantTopics: []string{"prices"},
		},
		"default limits": {
			queues:     many,
			topics:     many,
			wantQueues: many[:50],
			wantTopics: many[:50],
		},
		"different limits": {
			prepare:    func(c *Collector) { c.MaxQueues, c.MaxTopics = 2, 1 },
			queues:     many,
			topics:     many,
			wantQueues: many[:2],
			wantTopics: many[:1],
		},
		"no limits": {
			prepare:    func(c *Collector) { c.MaxQueues, c.MaxTopics = 0, 0 },
			queues:     many,
			topics:     many,
			wantQueues: many,
			wantTopics: many,
		},
		"limit counts only the destinations that the filter accepts": {
			prepare:    func(c *Collector) { c.MaxQueues, c.QueuesFilter = 1, "!a *" },
			queues:     []string{"a", "b", "c"},
			wantQueues: []string{"b"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &testActiveMQ{
				queues: queuesXML(t, test.queues...),
				topics: topicsXML(t, test.topics...),
			}, test.prepare)

			queues, topics := collectNames(t, c)
			assert.Equal(t, test.wantQueues, queues)
			assert.Equal(t, test.wantTopics, topics)
		})
	}
}

func TestCollector_DestinationsKeepTheirSlots(t *testing.T) {
	activemq := &testActiveMQ{
		queues: queuesXML(t, "a", "b", "c"),
		topics: topicsXML(t),
	}
	c := newTestCollector(t, activemq, func(c *Collector) { c.MaxQueues = 2 })

	collectQueues := func() []string {
		t.Helper()
		queues, _ := collectNames(t, c)
		return queues
	}
	assert.Equal(t, []string{"a", "b"}, collectQueues())

	activemq.queues = queuesXML(t, "c", "b", "a")
	assert.Equal(t, []string{"a", "b"}, collectQueues(), "the order of the page has changed")

	activemq.queues = queuesXML(t, "c", "b")
	activemq.topics = []byte("<topics>")
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)

	activemq.queues = queuesXML(t, "c", "b", "a")
	activemq.topics = topicsXML(t)
	assert.Equal(t, []string{"a", "b"}, collectQueues(), "a failed collection frees no slots")

	activemq.queues = queuesXML(t, "c", "b")
	assert.Equal(t, []string{"b"}, collectQueues())
	assert.Equal(t, []string{"b", "c"}, collectQueues(), "the slot of the deleted queue is free")
}

// The names of each case give one chart ID, and the queue that is seen first has the charts.
func TestCollector_DestinationsWithOneChartID(t *testing.T) {
	tests := map[string]struct {
		first string
		other string
	}{
		"dot":        {first: "orders.eu", other: "orders_eu"},
		"space":      {first: "orders eu", other: "orders_eu"},
		"backslash":  {first: `orders\eu`, other: "orders_eu"},
		"apostrophe": {first: "orders'eu", other: "orderseu"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			activemq := &testActiveMQ{
				queues: queuesXML(t, test.first, test.other),
				topics: topicsXML(t),
			}
			c := newTestCollector(t, activemq)
			var logs bytes.Buffer
			c.Logger = logger.NewWithWriter(&logs)
			engine := collecttest.NewChartEngine(t, c)

			created := createdCharts(collecttest.CollectPlan(t, c, engine))
			require.NotEmpty(t, created)
			for _, queue := range created {
				assert.Equal(t, test.first, queue)
			}
			assert.Contains(t, logs.String(), errSameChartID.Error())

			// The first queue keeps its charts when the order of the page changes.
			logs.Reset()
			activemq.queues = queuesXML(t, test.other, test.first)
			assert.Empty(t, createdCharts(collecttest.CollectPlan(t, c, engine)))
			assert.Empty(t, logs.String(), "the warning is not repeated in every collection")

			// The charts of the first queue are removed before the other queue gets charts with the same IDs.
			activemq.queues = queuesXML(t, test.other)
			assert.Empty(t, createdCharts(collecttest.CollectPlan(t, c, engine)))
			recreated := createdCharts(collecttest.CollectPlan(t, c, engine))
			assert.Len(t, recreated, len(created))
			for id := range created {
				assert.Equal(t, test.other, recreated[id])
			}
		})
	}
}

func TestCollector_SkippedDestinationsAreLoggedWithSecretReferences(t *testing.T) {
	c := newTestCollector(t, &testActiveMQ{
		queues: queuesXML(t, "orders.eu", "orders_eu", "invoices"),
		topics: topicsXML(t),
	}, func(c *Collector) { c.MaxQueues = 1 })

	// The logger of a job that uses secret references keeps only public errors.
	var logs bytes.Buffer
	c.Logger = logger.NewWithWriter(&logs).WithMessageSanitizer(jobruntime.LifecycleLogMessageSanitizer(
		func(err error) error {
			public, _ := dyncfg.PublicMessage(err)
			return errors.New(public)
		}))

	queues, _ := collectNames(t, c)
	assert.Equal(t, []string{"orders.eu"}, queues)
	assert.Contains(t, logs.String(), errSameChartID.Error())
	assert.Contains(t, logs.String(), errOverLimit.Error())
	assert.NotContains(t, logs.String(), "orders_eu")
}

// createdCharts returns the names of the destinations by the IDs of their new charts.
func createdCharts(plan chartengine.Plan) map[string]string {
	names := make(map[string]string)
	for _, action := range plan.Actions {
		if create, ok := action.(chartengine.CreateChartAction); ok {
			names[create.ChartID] = create.Labels["destination_name"]
		}
	}
	return names
}

// collectNames runs a collection and returns the sorted names of the destinations that have readings.
func collectNames(t *testing.T, c *Collector) (queues, topics []string) {
	t.Helper()
	series, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	for key := range series {
		var name, kind string
		if _, err := fmt.Sscanf(key, "consumers{destination_name=%q,destination_type=%q}", &name, &kind); err != nil {
			continue
		}
		if kind == "queue" {
			queues = append(queues, name)
		} else {
			topics = append(topics, name)
		}
	}
	slices.Sort(queues)
	slices.Sort(topics)
	return queues, topics
}
