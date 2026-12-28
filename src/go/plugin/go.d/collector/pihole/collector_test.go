// SPDX-License-Identifier: GPL-3.0-or-later

package pihole

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	configJSON := readFile(t, "testdata/config.json")
	configYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), configJSON, configYAML)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		prepare    func(*Collector)
		wantErr    string
		wantPublic bool // jobs that use secret references show the message
	}{
		"default config with a password": {},
		"missing URL": {
			prepare:    func(c *Collector) { c.URL = "" },
			wantErr:    "config validation: 'url' not set",
			wantPublic: true,
		},
		"URL without scheme": {
			prepare:    func(c *Collector) { c.URL = "127.0.0.1:80" },
			wantErr:    "config validation: the URL cannot be parsed",
			wantPublic: true,
		},
		"missing password": {
			prepare:    func(c *Collector) { c.Password = "" },
			wantErr:    "config validation: 'password' not set",
			wantPublic: true,
		},
		"missing TLS CA": {
			prepare: func(c *Collector) { c.TLSCA = "testdata/missing.pem" },
			wantErr: "init HTTP client",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Password = "synthetic"
			if test.prepare != nil {
				test.prepare(c)
			}
			err := c.Init(t.Context())
			if test.wantErr != "" {
				assert.ErrorContains(t, err, test.wantErr)
			} else {
				assert.NoError(t, err)
			}
			_, public := dyncfg.PublicMessage(err)
			assert.Equal(t, test.wantPublic, public)
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	summary := readFile(t, "testdata/v6.0.5/stats_summary.json")
	c := newTestCollector(t, &fakePihole{
		summary: string(summary),
	})
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

	got := collectValues(t, c)
	delete(got, "gravity_last_update_seconds_ago") // see TestCollector_BlocklistAge

	want := map[string]float64{
		"clients_active":                2,
		"gravity_domains_being_blocked": 131270,
		"queries_blocked":               1,
		"queries_cached":                204,
		"queries_forwarded":             45,
		"queries_percent_blocked":       1100,
		"queries_total":                 249,
	}
	var reply struct {
		Queries struct {
			Types, Status, Replies map[string]float64
		}
	}
	require.NoError(t, json.Unmarshal(summary, &reply))
	delete(reply.Queries.Replies, "BLOB") // not charted
	for prefix, counts := range map[string]map[string]float64{
		"queries_types_":   reply.Queries.Types,
		"queries_status_":  reply.Queries.Status,
		"queries_replies_": reply.Queries.Replies,
	} {
		for name, count := range counts {
			want[prefix+name] = count
		}
	}
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_BlocklistAge(t *testing.T) {
	tests := map[string]struct {
		lastUpdate int64
		want       float64
	}{
		"known":   {lastUpdate: time.Now().Add(-time.Hour).Unix(), want: 3600},
		"unknown": {lastUpdate: 0, want: math.NaN()},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &fakePihole{
				summary: fmt.Sprintf(
					`{"gravity":{"domains_being_blocked":42,"last_update":%d},"took":0}`,
					test.lastUpdate,
				),
			})

			got := collectValues(t, c)
			assert.InDelta(t, test.want, got["gravity_last_update_seconds_ago"], 10)
			assert.Equal(t, 42.0, got["gravity_domains_being_blocked"])
		})
	}
}

func TestCollector_CollectError(t *testing.T) {
	c := newTestCollector(t, &fakePihole{
		summary: "{",
	})

	assert.Error(t, c.Check(t.Context()))
	_, err := collecttest.CollectScalarSeries(c)
	assert.Error(t, err)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_Cleanup(t *testing.T) {
	New().Cleanup(t.Context()) // a job can fail before Init

	pihole := &fakePihole{summary: emptySummary}
	c := newTestCollector(t, pihole)
	require.NoError(t, c.Check(t.Context()))
	require.NotEmpty(t, pihole.sessionID)

	c.Cleanup(t.Context())
	assert.Empty(t, pihole.sessionID)
}

func newTestCollector(t *testing.T, pihole *fakePihole) *Collector {
	t.Helper()
	srv := httptest.NewServer(pihole)
	t.Cleanup(srv.Close)
	c := New()
	c.URL = srv.URL
	c.Password = "synthetic"
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// collectValues returns the values of one successful collection. The names of the breakdowns end with the field.
func collectValues(t *testing.T, c *Collector) map[string]float64 {
	t.Helper()
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	values := make(map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, _ metrix.LabelView, value float64) {
		values[name] = value
	})
	return values
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}
