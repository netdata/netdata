// SPDX-License-Identifier: GPL-3.0-or-later

package activemq

import (
	"context"
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(t, New(),
		readFile(t, "testdata/config.json"), readFile(t, "testdata/config.yaml"))
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare func(*Collector)
		wantErr string
	}{
		"default config": {},
		"missing URL": {
			prepare: func(c *Collector) { c.URL = "" },
			wantErr: "config validation: 'url' not set",
		},
		"URL without scheme": {
			prepare: func(c *Collector) { c.URL = "127.0.0.1:8161" },
			wantErr: "config validation: the URL cannot be parsed",
		},
		"missing Web Console path": {
			prepare: func(c *Collector) { c.Webadmin = "" },
			wantErr: "config validation: 'webadmin' not set",
		},
		"negative queue limit": {
			prepare: func(c *Collector) { c.MaxQueues = -1 },
			wantErr: "config validation: 'max_queues' must not be negative",
		},
		"negative topic limit": {
			prepare: func(c *Collector) { c.MaxTopics = -1 },
			wantErr: "config validation: 'max_topics' must not be negative",
		},
		"invalid queues filter": {
			prepare: func(c *Collector) { c.QueuesFilter = `ab\` },
			wantErr: "init queues filter",
		},
		"invalid topics filter": {
			prepare: func(c *Collector) { c.TopicsFilter = `ab\` },
			wantErr: "init topics filter",
		},
		"missing TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	activemq := &testActiveMQ{
		queues: readFile(t, "testdata/v6.2.0/queues.xml"),
		topics: readFile(t, "testdata/v6.2.0/topics.xml"),
	}
	c := newTestCollector(t, activemq)

	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	assert.Empty(t, c.queues.tracked)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`enqueued{destination_name="orders.eu",destination_type="queue"}`:    8,
		`dequeued{destination_name="orders.eu",destination_type="queue"}`:    8,
		`unprocessed{destination_name="orders.eu",destination_type="queue"}`: 0,
		`consumers{destination_name="orders.eu",destination_type="queue"}`:   1,

		`enqueued{destination_name="reports & <exports>",destination_type="queue"}`:    5,
		`dequeued{destination_name="reports & <exports>",destination_type="queue"}`:    0,
		`unprocessed{destination_name="reports & <exports>",destination_type="queue"}`: 5,
		`consumers{destination_name="reports & <exports>",destination_type="queue"}`:   0,

		`enqueued{destination_name="prices",destination_type="topic"}`:    8,
		`dequeued{destination_name="prices",destination_type="topic"}`:    3,
		`unprocessed{destination_name="prices",destination_type="topic"}`: 5,
		`consumers{destination_name="prices",destination_type="topic"}`:   1,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_Errors(t *testing.T) {
	const nothingToMonitor = "no queues or topics to monitor; " +
		"check that ActiveMQ has them and that the filters accept them"

	tests := map[string]struct {
		activemq   testActiveMQ
		prepare    func(*Collector)
		wantErr    string
		wantPublic string
		checkOnly  bool // the job keeps running when this happens later
	}{
		"no queues or topics": {
			activemq: testActiveMQ{
				queues: queuesXML(t),
				topics: topicsXML(t),
			},
			wantErr:    nothingToMonitor,
			wantPublic: nothingToMonitor,
			checkOnly:  true,
		},
		"only advisory topics": {
			activemq: testActiveMQ{
				queues: queuesXML(t),
				topics: topicsXML(t, "ActiveMQ.Advisory.MasterBroker"),
			},
			wantErr:    nothingToMonitor,
			wantPublic: nothingToMonitor,
			checkOnly:  true,
		},
		"filters accept nothing": {
			activemq: testActiveMQ{
				queues: queuesXML(t, "orders"),
				topics: topicsXML(t, "prices"),
			},
			prepare:    func(c *Collector) { c.QueuesFilter, c.TopicsFilter = "!*", "orders" },
			wantErr:    nothingToMonitor,
			wantPublic: nothingToMonitor,
			checkOnly:  true,
		},
		"wrong login": {
			activemq: testActiveMQ{
				statusCode: http.StatusUnauthorized,
			},
			wantErr:    "returned HTTP status code: 401",
			wantPublic: "ActiveMQ rejected the login; check the username and password",
		},
		"user without a role": {
			activemq: testActiveMQ{
				statusCode: http.StatusForbidden,
			},
			wantErr:    "returned HTTP status code: 403",
			wantPublic: "ActiveMQ denied access; check that the user has a role for the Web Console",
		},
		"wrong Web Console path": {
			activemq: testActiveMQ{
				queues: queuesXML(t, "orders"),
				topics: topicsXML(t, "prices"),
			},
			prepare:    func(c *Collector) { c.Webadmin = "console" },
			wantErr:    "returned HTTP status code: 404",
			wantPublic: "ActiveMQ Web Console not found; check the URL and the 'webadmin' path",
		},
		"queues page of another application": {
			activemq: testActiveMQ{
				queues: []byte("<html></html>"),
				topics: topicsXML(t, "prices"),
			},
			wantErr: "expected element type <queues>",
		},
		"incomplete topics page": {
			activemq: testActiveMQ{
				queues: queuesXML(t, "orders"),
				topics: []byte("<topics>"),
			},
			wantErr: "error on parsing response",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &test.activemq, test.prepare)

			err := c.Check(t.Context())
			require.ErrorContains(t, err, test.wantErr)
			public, _ := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)

			series, err := collecttest.CollectScalarSeries(c)
			assert.Empty(t, series)
			if test.checkOnly {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, test.wantErr)
			}
		})
	}
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, &testActiveMQ{
		queues: queuesXML(t, "orders"),
		topics: topicsXML(t),
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}

func queuesXML(t *testing.T, names ...string) []byte {
	t.Helper()
	var page queuesPage
	for _, name := range names {
		page.Items = append(page.Items, destination{
			Name: name,
		})
	}
	return marshalXML(t, page)
}

// topicsXML adds a space to the end of each name, as ActiveMQ does.
func topicsXML(t *testing.T, names ...string) []byte {
	t.Helper()
	var page topicsPage
	for _, name := range names {
		page.Items = append(page.Items, destination{
			Name: name + " ",
		})
	}
	return marshalXML(t, page)
}

func marshalXML(t *testing.T, page any) []byte {
	t.Helper()
	data, err := xml.Marshal(page)
	require.NoError(t, err)
	return data
}

// testActiveMQ is a server with a Web Console at the default path.
type testActiveMQ struct {
	queues     []byte
	topics     []byte
	statusCode int // the answer to every request, when set
}

func (s *testActiveMQ) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case s.statusCode != 0:
		w.WriteHeader(s.statusCode)
	case r.Method == http.MethodGet && r.RequestURI == "/admin/xml/queues.jsp":
		_, _ = w.Write(s.queues)
	case r.Method == http.MethodGet && r.RequestURI == "/admin/xml/topics.jsp":
		_, _ = w.Write(s.topics)
	default:
		http.NotFound(w, r)
	}
}

// newTestCollector returns a collector of the server. Change the pages of the server between collections only.
func newTestCollector(t *testing.T, activemq *testActiveMQ, prepare ...func(*Collector)) *Collector {
	t.Helper()
	srv := httptest.NewServer(activemq)
	t.Cleanup(srv.Close)

	c := New()
	c.URL = srv.URL
	for _, fn := range prepare {
		if fn != nil {
			fn(c)
		}
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
