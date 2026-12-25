// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, New(), json, yaml)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		setup   func(*Collector)
		wantErr string
	}{
		"defaults": {},
		"missing URL": {
			setup:   func(c *Collector) { c.URL = "" },
			wantErr: "url not set",
		},
		"missing Web Console path": {
			setup:   func(c *Collector) { c.Webadmin = "" },
			wantErr: "webadmin",
		},
		"invalid queue filter": {
			setup:   func(c *Collector) { c.QueuesFilter = "ab\\" },
			wantErr: "queues filter",
		},
		"invalid topic filter": {
			setup:   func(c *Collector) { c.TopicsFilter = "ab\\" },
			wantErr: "topics filter",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.setup != nil {
				test.setup(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	tests := map[string]struct {
		pages   inventory
		wantErr string
	}{
		"queue only":   {pages: reports("orders", "")},
		"topic only":   {pages: reports("", "events")},
		"empty broker": {pages: reports("", ""), wantErr: "no metrics"},
		"only advisory destinations": {
			pages:   reports("ActiveMQ.Advisory.Queue", "ActiveMQ.Advisory.MasterBroker"),
			wantErr: "no metrics",
		},
		"all filtered": {pages: reports("skip", "skip"), wantErr: "no metrics"},
		"missing page": {pages: inventory{}, wantErr: "404"},
		"invalid XML":  {pages: inventory{queues: "hello and goodbye!"}, wantErr: "queues"},
		"invalid size": {
			pages:   inventory{queues: `<queues><queue name="a"><stats size="oops"/></queue></queues>`, topics: "<topics/>"},
			wantErr: "queues",
		},
		"wrong topics root": {
			pages:   inventory{queues: "<queues/>", topics: "<queues/>"},
			wantErr: "topics",
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, test.pages)
			c.QueuesFilter, c.TopicsFilter = "!skip* *", "!skip* *"
			require.NoError(t, c.Init(t.Context()))
			err := c.Check(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c, _ := newTestCollector(t, inventory{
		queues: `<queues>
          <queue name="orders.eu">
            <stats size="12" consumerCount="3" enqueueCount="40" dequeueCount="32"/>
            <feed><atom>queueBrowse/orders.eu?view=rss&amp;feedType=atom_1.0</atom></feed>
          </queue>
          <queue name="ActiveMQ.Advisory.Queue"><stats consumerCount="1" enqueueCount="1" dequeueCount="0"/></queue>
        </queues>`,
		topics: `<topics>
          <topic name="orders.eu "><stats size="0" consumerCount="0" enqueueCount="5" dequeueCount="7"/></topic>
          <topic name="ActiveMQ.Advisory.Topic "><stats consumerCount="1" enqueueCount="1" dequeueCount="0"/></topic>
        </topics>`,
	})
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`consumers{destination_name="orders.eu",destination_type="queue"}`:   3,
		`enqueued{destination_name="orders.eu",destination_type="queue"}`:    40,
		`dequeued{destination_name="orders.eu",destination_type="queue"}`:    32,
		`unprocessed{destination_name="orders.eu",destination_type="queue"}`: 8,
		`consumers{destination_name="orders.eu",destination_type="topic"}`:   0,
		`enqueued{destination_name="orders.eu",destination_type="topic"}`:    5,
		`dequeued{destination_name="orders.eu",destination_type="topic"}`:    7,
		`unprocessed{destination_name="orders.eu",destination_type="topic"}`: -2,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Limits(t *testing.T) {
	c, set := newTestCollector(t, reports("ignore a b", "ignore x y"))
	c.MaxQueues, c.MaxTopics = 1, 1
	c.QueuesFilter, c.TopicsFilter = "!ignore *", "!ignore* *"
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))

	check := func(queues, topics, wantQueue, wantTopic string, queueConsumers float64) {
		t.Helper()
		set(reports(queues, topics))
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Len(t, got, 8)
		queueKey := fmt.Sprintf(`consumers{destination_name=%q,destination_type="queue"}`, wantQueue)
		assert.Equal(t, queueConsumers, got[queueKey])
		assert.Contains(t, got, fmt.Sprintf(`consumers{destination_name=%q,destination_type="topic"}`, wantTopic))
	}
	check("b a", "y x", "a", "x", 2)
	check("c b", "y x", "c", "x", 1)
	check("b c", "z y", "c", "z", 2)
}

func TestCollector_DefaultAndUnlimited(t *testing.T) {
	var names []string
	for i := range 51 {
		names = append(names, fmt.Sprintf("orders.%d", i))
	}
	destinations := strings.Join(names, " ")
	for name, test := range map[string]struct {
		unlimited bool
		want      int
	}{
		"default":   {want: 50},
		"unlimited": {unlimited: true, want: 51},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := newTestCollector(t, reports("skip "+destinations, "skip "+destinations))
			c.QueuesFilter, c.TopicsFilter = "!skip *", "orders.*"
			if test.unlimited {
				c.MaxQueues, c.MaxTopics = 0, 0
			}
			require.NoError(t, c.Init(t.Context()))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Len(t, got, test.want*8)
			for _, kind := range []string{"queue", "topic"} {
				for i, dest := range names[:test.want] {
					key := fmt.Sprintf(`consumers{destination_name=%q,destination_type=%q}`, dest, kind)
					assert.Equal(t, float64(i+2), got[key], key)
				}
			}
		})
	}
}

func TestCollector_FailedPollPreservesSelection(t *testing.T) {
	c, set := newTestCollector(t, reports("a", "x"))
	c.MaxQueues = 1
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	failed := reports("b", "y")
	failed.topics = "<topics>"
	set(failed)
	_, err := collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "topics")
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	set(reports("b a", "x"))
	before, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Contains(t, before, `consumers{destination_name="a",destination_type="queue"}`)

	for _, bad := range []inventory{failed, {queues: "<queues>", topics: "<topics/>"}, {}} {
		set(bad)
		_, err = collecttest.CollectScalarSeries(c)
		require.Error(t, err)
		assert.EqualValues(t, 1, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	}
	set(reports("b a", "x"))
	after, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestCollector_Canceled(t *testing.T) {
	c, _ := newTestCollector(t, reports("a", "x"))
	require.NoError(t, c.Init(t.Context()))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	assert.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

type inventory struct {
	queues, topics string
}

func reports(queues, topics string) inventory {
	page := func(kind, names string) string {
		var b strings.Builder
		fmt.Fprintf(&b, "<%ss>", kind)
		for i, name := range strings.Fields(names) {
			if kind == "topic" {
				name += " "
			}
			fmt.Fprintf(&b, `<%s name="%s"><stats size="1" consumerCount="%d" enqueueCount="2" dequeueCount="1"/></%s>`,
				kind, name, i+1, kind)
		}
		fmt.Fprintf(&b, "</%ss>", kind)
		return b.String()
	}
	return inventory{
		queues: page("queue", queues),
		topics: page("topic", topics),
	}
}

func newTestCollector(t *testing.T, initial inventory) (*Collector, func(inventory)) {
	t.Helper()
	var pages atomic.Value
	pages.Store(initial)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := pages.Load().(inventory)
		var body string
		switch r.URL.Path {
		case "/webadmin/xml/queues.jsp":
			body = data.queues
		case "/webadmin/xml/topics.jsp":
			body = data.topics
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	c := collectorapi.DefaultRegistry["activemq"].CreateV2().(*Collector)
	c.URL = srv.URL
	c.Webadmin = "webadmin"
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, func(data inventory) { pages.Store(data) }
}
