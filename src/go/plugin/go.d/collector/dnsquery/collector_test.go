// SPDX-License-Identifier: GPL-3.0-or-later

package dnsquery

import (
	"context"
	"errors"
	"math"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	json, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	yaml, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, json, yaml)
}

func TestCollector_Init(t *testing.T) {
	for name, tc := range map[string]struct {
		configure   func(*Collector)
		wantTypes   []string
		wantNetwork string
		wantErr     string
	}{
		"default settings with a target": {
			wantTypes:   []string{"A"},
			wantNetwork: "udp",
		},
		"deprecated record type adds a type": {
			configure:   func(c *Collector) { c.RecordType = "MX" },
			wantTypes:   []string{"A", "MX"},
			wantNetwork: "udp",
		},
		"deprecated record type already listed": {
			configure:   func(c *Collector) { c.RecordType = "A" },
			wantTypes:   []string{"A"},
			wantNetwork: "udp",
		},
		"deprecated record type alone": {
			configure: func(c *Collector) {
				c.RecordType = "MX"
				c.RecordTypes = nil
			},
			wantTypes:   []string{"MX"},
			wantNetwork: "udp",
		},
		"empty network means udp": {
			configure:   func(c *Collector) { c.Network = "" },
			wantTypes:   []string{"A"},
			wantNetwork: "udp",
		},
		"tcp network": {
			configure:   func(c *Collector) { c.Network = "tcp" },
			wantTypes:   []string{"A"},
			wantNetwork: "tcp",
		},
		"missing domains": {
			configure: func(c *Collector) { c.Domains = nil },
			wantErr:   "config validation: no domains specified",
		},
		"invalid network": {
			configure: func(c *Collector) { c.Network = "gcp" },
			wantErr:   `config validation: network: must be "udp", "tcp" or "tcp-tls", got "gcp"`,
		},
		"missing record types": {
			configure: func(c *Collector) { c.RecordTypes = nil },
			wantErr:   "config validation: no record types specified",
		},
		"unknown record type": {
			configure: func(c *Collector) { c.RecordTypes = []string{"B"} },
			wantErr:   `config validation: unknown record type "B"`,
		},
		"duplicate record types": {
			configure: func(c *Collector) { c.RecordTypes = []string{"MX", "MX"} },
			wantErr:   `config validation: record type "MX" is listed twice`,
		},
		"duplicate servers": {
			configure: func(c *Collector) { c.Servers = []string{"ns", "ns"} },
			wantErr:   `config validation: server "ns" is listed twice`,
		},
		"servers sharing charts": {
			configure: func(c *Collector) { c.Servers = []string{"ns.example", "ns_example"} },
			wantErr:   `config validation: servers "ns.example" and "ns_example" would share the same charts`,
		},
		"whitespace in server": {
			configure: func(c *Collector) { c.Servers = []string{"ns example"} },
			wantErr:   `config validation: server "ns example" contains whitespace`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Domains = []string{"example.org"}
			c.Servers = []string{"192.0.2.1"}
			var network string
			c.newDNSClient = func(clientNetwork string, _ time.Duration) dnsClient {
				network = clientNetwork
				return &dns.Client{}
			}
			if tc.configure != nil {
				tc.configure(c)
			}

			err := c.Init(t.Context())
			defer c.Cleanup(t.Context())

			if tc.wantErr != "" {
				assert.EqualError(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			var types []string
			for _, q := range c.queries {
				types = append(types, q.recordType)
			}
			assert.Equal(t, tc.wantTypes, types)
			assert.Equal(t, tc.wantNetwork, network)
		})
	}
}

func TestCollector_Check(t *testing.T) {
	c := newTestCollector(t, func(context.Context, *dns.Msg, string) (*dns.Msg, time.Duration, error) {
		t.Error("Check must not query DNS")
		return nil, 0, errors.New("unexpected query")
	})

	assert.NoError(t, c.Check(t.Context()))
}

func TestCollector_DNSClient(t *testing.T) {
	c := New()
	c.Domains = []string{"example.org"}
	c.Servers = []string{"192.0.2.1"}
	c.Network = "tcp-tls"
	c.Timeout = confopt.Duration(5 * time.Second)
	var clients int
	c.newDNSClient = func(network string, timeout time.Duration) dnsClient {
		clients++
		assert.Equal(t, "tcp-tls", network)
		assert.Equal(t, 5*time.Second, timeout)
		return exchangeFunc(func(_ context.Context, msg *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
			return new(dns.Msg).SetReply(msg), time.Millisecond, nil
		})
	}
	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())

	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, 1, clients, "one client for the job")

	// The timeout bounds connecting as well as the answer.
	client, ok := New().newDNSClient("tcp", 3*time.Second).(*dns.Client)
	require.True(t, ok)
	assert.Equal(t, "tcp", client.Net)
	assert.Equal(t, 3*time.Second, client.Timeout)
}

func TestCollector_Collect(t *testing.T) {
	c := New()
	c.Domains = []string{"example.org", "example.net."}
	c.Servers = []string{"192.0.2.1", "2001:db8::1"}
	c.Network = "tcp"
	c.Port = 8053
	c.RecordTypes = []string{"A", "AAAA"}

	var questions []string
	var mu sync.Mutex
	c.newDNSClient = func(string, time.Duration) dnsClient {
		return exchangeFunc(func(_ context.Context, msg *dns.Msg, addr string) (*dns.Msg, time.Duration, error) {
			q := msg.Question[0]
			mu.Lock()
			questions = append(questions, q.Name)
			mu.Unlock()

			reply := new(dns.Msg).SetReply(msg)
			switch addr {
			case "192.0.2.1:8053":
				if q.Qtype == dns.TypeAAAA {
					reply.Rcode = dns.RcodeNameError
					return reply, 321 * time.Microsecond, nil
				}
				return reply, 12345678 * time.Nanosecond, nil
			case "[2001:db8::1]:8053":
				if q.Qtype == dns.TypeAAAA {
					return nil, time.Second, errors.New("timeout")
				}
				return reply, 0, nil
			default:
				t.Errorf("unexpected address %q", addr)
				return nil, 0, errors.New("unexpected address")
			}
		})
	}

	require.NoError(t, c.Init(t.Context()))
	defer c.Cleanup(t.Context())
	plan := collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	require.Len(t, questions, len(c.Servers)*len(c.RecordTypes))
	assert.Contains(t, []string{"example.org.", "example.net."}, questions[0])
	for _, domain := range questions {
		assert.Equal(t, questions[0], domain, "queries in one poll must use the same domain")
	}

	reader := c.MetricStore().Read()
	var wantLabels []map[string]string
	for _, tc := range []struct {
		server, recordType, status string
		ns                         float64
	}{
		{"192.0.2.1", "A", statusSuccess, 12345678},
		{"192.0.2.1", "AAAA", statusDNSError, 321000},
		{"2001:db8::1", "A", statusSuccess, 0},
		{"2001:db8::1", "AAAA", statusNetworkError, math.NaN()},
	} {
		labels := map[string]string{"server": tc.server, "record_type": tc.recordType, "network": "tcp"}
		wantLabels = append(wantLabels, labels)

		status, ok := reader.StateSet("query_status", labels)
		require.True(t, ok, "%v", labels)
		wantStates := make(map[string]bool)
		for _, state := range queryStatuses {
			wantStates[state] = state == tc.status
		}
		assert.Equal(t, wantStates, status.States, "%v", labels)

		rtt, ok := reader.MeasureSet("query_time", labels)
		require.True(t, ok, "%v", labels)
		require.Len(t, rtt.Values, 1)
		if math.IsNaN(tc.ns) {
			assert.True(t, math.IsNaN(rtt.Values[0]), "a query without an answer leaves a gap: %v", labels)
		} else {
			assert.Equal(t, tc.ns, rtt.Values[0], "%v", labels)
		}
	}

	byContext := make(map[string][]map[string]string)
	for _, action := range plan.Actions {
		if a, ok := action.(chartengine.CreateChartAction); ok {
			byContext[a.Meta.Context] = append(byContext[a.Meta.Context], a.Labels)
		}
	}
	charts, err := collecttest.ChartTemplateCharts(c.ChartTemplateYAML())
	require.NoError(t, err)
	for ctx := range charts {
		assert.ElementsMatch(t, wantLabels, byContext[ctx], ctx)
	}
}

func TestCollector_CollectCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var first sync.Once
	c := newTestCollector(t, func(got context.Context, msg *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
		first.Do(func() {
			cancel()
			assert.ErrorIs(t, got.Err(), context.Canceled, "queries use the collection context")
		})
		return new(dns.Msg).SetReply(msg), time.Millisecond, nil
	})
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)

	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()

	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, store.Read().CollectMeta().LastSuccessSeq)
}

func newTestCollector(t *testing.T, exchange exchangeFunc) *Collector {
	t.Helper()
	c := New()
	c.Domains = []string{"example.org"}
	c.Servers = []string{"192.0.2.1"}
	c.newDNSClient = func(string, time.Duration) dnsClient { return exchange }
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

type exchangeFunc func(context.Context, *dns.Msg, string) (*dns.Msg, time.Duration, error)

func (f exchangeFunc) ExchangeContext(ctx context.Context, msg *dns.Msg, addr string) (*dns.Msg, time.Duration, error) {
	return f(ctx, msg, addr)
}
