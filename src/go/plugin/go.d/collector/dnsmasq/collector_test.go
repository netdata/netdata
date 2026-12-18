// SPDX-License-Identifier: GPL-3.0-or-later

package dnsmasq

import (
	"context"
	"errors"
	"fmt"
	"os"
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
	configJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	configYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)

	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config     Config
		wantClient *dns.Client
		wantErr    string
	}{
		"default config": {
			config: New().Config,
			wantClient: &dns.Client{
				Net:     "udp",
				Timeout: time.Second,
			},
		},
		"empty protocol means udp": {
			config: Config{
				Address: "127.0.0.1:53",
			},
			wantClient: &dns.Client{
				Net: "udp",
			},
		},
		"tcp-tls": {
			config: Config{
				Address:  "127.0.0.1:853",
				Protocol: protocolTCPTLS,
				Timeout:  confopt.Duration(2 * time.Second),
			},
			wantClient: &dns.Client{
				Net:     "tcp-tls",
				Timeout: 2 * time.Second,
			},
		},
		"missing address": {
			config: Config{
				Protocol: protocolUDP,
			},
			wantErr: "address is not set",
		},
		"invalid protocol": {
			config: Config{
				Address:  "127.0.0.1:53",
				Protocol: "http",
			},
			wantErr: `protocol: must be "udp", "tcp" or "tcp-tls", got "http"`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
			} else {
				require.NoError(t, err)
				assert.Equal(t, test.wantClient, c.dnsClient)
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	c := newTestCollector(t, validAnswers().reply)
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{
		`servers_queries{measure_field="queries"}`:               17,
		`servers_failed_queries{measure_field="failed_queries"}`: 9,
		`cache_hits{measure_field="hits"}`:                       100,
		`cache_misses{measure_field="misses"}`:                   50,
		`cache_insertions{measure_field="insertions"}`:           10,
		`cache_evictions{measure_field="evictions"}`:             5,
		`cache_size{measure_field="size"}`:                       999,
	}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CheckAndCollectErrors(t *testing.T) {
	tests := map[string]struct {
		question string
		reply    *dns.Msg
		err      error
		wantErr  string
	}{
		"exchange error on last question": {
			question: "misses.bind.",
			err:      errors.New("exchange failed"),
			wantErr:  "query misses.bind at 127.0.0.1:53: exchange failed",
		},
		"nil response": {
			question: "hits.bind.",
			wantErr:  "query hits.bind at 127.0.0.1:53: empty DNS response",
		},
		"server failure": {
			question: "cachesize.bind.",
			reply: &dns.Msg{
				MsgHdr: dns.MsgHdr{
					Rcode: dns.RcodeServerFailure,
				},
			},
			wantErr: "query cachesize.bind at 127.0.0.1:53: response code SERVFAIL (2)",
		},
		"no answers to any question": {
			reply:   &dns.Msg{},
			wantErr: "127.0.0.1:53 returned no dnsmasq statistics",
		},
		"missing server field": {
			question: "servers.bind.",
			reply:    txtReply("servers.bind.", "192.0.2.1#53 1"),
			wantErr:  `parse servers.bind from 127.0.0.1:53: server entry "192.0.2.1#53 1": expected an address and two counts`,
		},
		"malformed second server": {
			question: "servers.bind.",
			reply:    txtReply("servers.bind.", "192.0.2.1#53 10 0", "192.0.2.2#53 4 bad"),
			wantErr:  `parse servers.bind from 127.0.0.1:53: failed queries: invalid count "bad"`,
		},
		"non-integer server count": {
			question: "servers.bind.",
			reply:    txtReply("servers.bind.", "192.0.2.1#53 NaN 0"),
			wantErr:  `parse servers.bind from 127.0.0.1:53: queries: invalid count "NaN"`,
		},
		"extra cache field": {
			question: "hits.bind.",
			reply:    txtReply("hits.bind.", "1", "2"),
			wantErr:  "parse hits.bind from 127.0.0.1:53: expected a single value",
		},
		"invalid cache statistic": {
			question: "misses.bind.",
			reply:    txtReply("misses.bind.", "bad"),
			wantErr:  `parse misses.bind from 127.0.0.1:53: invalid count "bad"`,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			answers := validAnswers()
			c := newTestCollector(t, func(ctx context.Context, question string) (*dns.Msg, error) {
				if test.question == "" || question == test.question {
					return test.reply, test.err
				}
				return answers.reply(ctx, question)
			})

			require.ErrorContains(t, c.Check(t.Context()), test.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, test.wantErr)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)

			c.dnsClient = exchangeFunc(answers.reply)
			_, err = collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
}

func TestCollector_CollectCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	answers := validAnswers()
	c := newTestCollector(t, func(got context.Context, question string) (*dns.Msg, error) {
		if question == "misses.bind." {
			cancel()
			require.ErrorIs(t, got.Err(), context.Canceled)
		}
		return answers.reply(got, question)
	})

	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	defer cycle.AbortCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
}

func TestCollector_MissingAnswers(t *testing.T) {
	answers := validAnswers()
	c := newTestCollector(t, answers.reply)
	require.NoError(t, c.Check(t.Context()))
	engine := collecttest.NewChartEngine(t, c)

	// A server without upstream resolvers returns an empty servers.bind TXT record.
	answers["servers.bind."] = nil
	delete(answers, "misses.bind.")

	// Start with a partial response and keep it past both chart and store expiry.
	var firstGaps []string
	for i := range 12 {
		var gaps []string
		var values []int64
		for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
			switch a := action.(type) {
			case chartengine.CreateChartAction:
				require.Zero(t, i, "chart recreated after a missing answer")
				assert.Empty(t, a.Labels)
			case chartengine.UpdateChartAction:
				for _, v := range a.Values {
					if v.IsEmpty {
						gaps = append(gaps, a.ChartID+"/"+v.Name)
					} else {
						values = append(values, v.Int64)
					}
				}
			}
		}
		assert.ElementsMatch(t, []int64{999, 10, 5, 100}, values)
		if i == 0 {
			require.NotEmpty(t, gaps)
			firstGaps = gaps
		}
		assert.ElementsMatch(t, firstGaps, gaps)
	}

	// Only the missing readings now report zero. They must fill the gaps in place.
	answers["servers.bind."] = []string{"192.0.2.1#53 0 0"}
	answers["misses.bind."] = []string{"0"}
	var zeros []string
	for _, action := range collecttest.CollectPlan(t, c, engine).Actions {
		update, ok := action.(chartengine.UpdateChartAction)
		require.True(t, ok, "unexpected chart change %T", action)
		for _, v := range update.Values {
			assert.False(t, v.IsEmpty, v.Name)
			if v.Int64 == 0 {
				zeros = append(zeros, update.ChartID+"/"+v.Name)
			}
		}
	}
	assert.ElementsMatch(t, firstGaps, zeros)
}

func newTestCollector(t *testing.T, exchange exchangeFunc) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	c.dnsClient = exchange
	return c
}

type exchangeFunc func(context.Context, string) (*dns.Msg, error)

func (f exchangeFunc) ExchangeContext(ctx context.Context, msg *dns.Msg, _ string) (*dns.Msg, time.Duration, error) {
	if len(msg.Question) != 1 || msg.Question[0].Qtype != dns.TypeTXT || msg.Question[0].Qclass != dns.ClassCHAOS {
		return nil, 0, fmt.Errorf("expected a single CHAOS TXT question, got %v", msg.Question)
	}
	resp, err := f(ctx, msg.Question[0].Name)
	return resp, 0, err
}

type dnsAnswers map[string][]string

func validAnswers() dnsAnswers {
	return dnsAnswers{
		"servers.bind.":    {"192.0.2.1#53 10 5", "192.0.2.2#53 4 3", "192.0.2.3#53 3 1"},
		"cachesize.bind.":  {"999"},
		"insertions.bind.": {"10"},
		"evictions.bind.":  {"5"},
		"hits.bind.":       {"100"},
		"misses.bind.":     {"50"},
	}
}

func (a dnsAnswers) reply(_ context.Context, question string) (*dns.Msg, error) {
	if question == "auth.bind." {
		return nil, errors.New("authoritative DNS is unavailable")
	}
	if txt, ok := a[question]; ok {
		return txtReply(question, txt...), nil
	}
	return &dns.Msg{}, nil
}

func txtReply(name string, values ...string) *dns.Msg {
	return &dns.Msg{
		Answer: []dns.RR{&dns.TXT{
			Hdr: dns.RR_Header{
				Name:   name,
				Rrtype: dns.TypeTXT,
				Class:  dns.ClassCHAOS,
			},
			Txt: values,
		}},
	}
}
