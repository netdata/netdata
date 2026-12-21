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
		configure func(*Collector)
		wantErr   bool
	}{
		"default settings with a target": {},
		"deprecated record type": {
			configure: func(c *Collector) {
				c.RecordType = "MX"
				c.RecordTypes = nil
			},
		},
		"missing domains": {
			configure: func(c *Collector) { c.Domains = nil },
			wantErr:   true,
		},
		"invalid transport": {
			configure: func(c *Collector) { c.Network = "gcp" },
			wantErr:   true,
		},
		"missing record types": {
			configure: func(c *Collector) { c.RecordTypes = nil },
			wantErr:   true,
		},
		"unknown record type": {
			configure: func(c *Collector) { c.RecordTypes = []string{"B"} },
			wantErr:   true,
		},
		"duplicate record types": {
			configure: func(c *Collector) { c.RecordTypes = []string{"MX", "MX"} },
			wantErr:   true,
		},
		"deprecated record type duplicates a configured type": {
			configure: func(c *Collector) { c.RecordType = "A" },
			wantErr:   true,
		},
		"duplicate servers": {
			configure: func(c *Collector) { c.Servers = []string{"ns", "ns"} },
			wantErr:   true,
		},
		"colliding server names": {
			configure: func(c *Collector) { c.Servers = []string{"ns.example", "ns_example"} },
			wantErr:   true,
		},
		"whitespace in server": {
			configure: func(c *Collector) { c.Servers = []string{"ns example"} },
			wantErr:   true,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Domains = []string{"example.org"}
			c.Servers = []string{"192.0.2.1"}
			if tc.configure != nil {
				tc.configure(c)
			}
			err := c.Init(t.Context())
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_CheckAndClientReuse(t *testing.T) {
	c := New()
	c.Domains = []string{"example.org"}
	c.Servers = []string{"192.0.2.1"}
	c.Network = "tcp-tls"
	var clients int
	c.newDNSClient = func(network string, timeout time.Duration) dnsClient {
		clients++
		assert.Equal(t, "tcp-tls", network)
		assert.Equal(t, 2*time.Second, timeout)
		return exchangeFunc(func(_ context.Context, msg *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
			return new(dns.Msg).SetReply(msg), time.Millisecond, nil
		})
	}

	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, clients, "detection must not query DNS")
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	engine := collecttest.NewChartEngine(t, c)
	collecttest.CollectPlan(t, c, engine)
	collecttest.CollectPlan(t, c, engine)
	assert.Equal(t, 1, clients, "reuse the client across polls")
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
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
		{"192.0.2.1", "A", "success", 12345678},
		{"192.0.2.1", "AAAA", "dns_error", 321000},
		{"2001:db8::1", "A", "success", 0},
		{"2001:db8::1", "AAAA", "network_error", math.NaN()},
	} {
		labels := map[string]string{"server": tc.server, "record_type": tc.recordType, "network": "tcp"}
		wantLabels = append(wantLabels, labels)
		status, ok := reader.StateSet("query_status", labels)
		require.True(t, ok, "%v", labels)
		assert.Equal(t, map[string]bool{
			"success":       tc.status == "success",
			"network_error": tc.status == "network_error",
			"dns_error":     tc.status == "dns_error",
		}, status.States, "%v", labels)
		rtt, ok := reader.MeasureSet("query_time", labels)
		require.True(t, ok, "%v", labels)
		require.Len(t, rtt.Values, 1)
		if math.IsNaN(tc.ns) {
			assert.True(t, math.IsNaN(rtt.Values[0]), "%v", labels)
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

	c.Cleanup(t.Context())
}

func TestCollector_QueryTimeGap(t *testing.T) {
	unavailable := true
	c := newTestCollector(t, func(_ context.Context, msg *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
		if unavailable {
			return nil, time.Second, errors.New("timeout")
		}
		return new(dns.Msg).SetReply(msg), 5 * time.Millisecond, nil
	})
	engine := collecttest.NewChartEngine(t, c)

	// Start with an unreachable server and stay down past normal chart expiry.
	var timingChart string
	for i := range 12 {
		var gaps []string
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			if update, ok := action.(chartengine.UpdateChartAction); ok {
				for _, v := range update.Values {
					if v.IsEmpty {
						gaps = append(gaps, update.ChartID)
					}
				}
			} else {
				require.Zero(t, i, "unexpected chart change %T", action)
			}
		}
		require.Len(t, gaps, 1)
		if i == 0 {
			timingChart = gaps[0]
		}
		assert.Equal(t, timingChart, gaps[0])
	}

	unavailable = false
	var timings []int64
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok, "unexpected chart change %T", action)
		for _, v := range update.Values {
			assert.False(t, v.IsEmpty)
			if update.ChartID == timingChart {
				timings = append(timings, v.Int64)
			}
		}
	}
	assert.Equal(t, []int64{5000000}, timings)
}

func TestCollector_CollectCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var first sync.Once
	c := newTestCollector(t, func(got context.Context, msg *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
		first.Do(func() {
			cancel()
			assert.ErrorIs(t, got.Err(), context.Canceled)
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
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	assert.Equal(t, uint64(1), store.Read().CollectMeta().LastSuccessSeq)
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
