// SPDX-License-Identifier: GPL-3.0-or-later

package rspamd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	dataJSON, err := os.ReadFile("testdata/config.json")
	require.NoError(t, err)
	dataYAML, err := os.ReadFile("testdata/config.yaml")
	require.NoError(t, err)
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataJSON, dataYAML)
}

func TestCollector_ChartTemplate(t *testing.T) {
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)

	c := New()
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, template, nil)
}

func TestCollector_Init(t *testing.T) {
	tests := map[string]struct {
		config  Config
		wantErr bool
	}{
		"default config": {config: New().Config},
		"missing URL":    {wantErr: true},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Config = test.config
			err := c.Init(t.Context())
			if test.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	stat, err := os.ReadFile("testdata/v3.4-stat.json")
	require.NoError(t, err)

	tests := map[string]struct {
		response string
		want     map[string]float64
	}{
		"Rspamd 3.4 omits some actions": {
			response: string(stat),
			want: map[string]float64{
				"ham_total":                     1,
				"spam_total":                    1,
				"actions_reject_total":          1,
				"actions_soft_reject_total":     1,
				"actions_rewrite_subject_total": 1,
				"actions_add_header_total":      1,
				"actions_greylist_total":        1,
				"actions_custom_total":          0,
				"actions_discard_total":         0,
				"actions_quarantine_total":      0,
				"actions_no_action_total":       1,
				"scanned_total":                 1,
				"learned_total":                 1,
				"connections_total":             1,
				"control_connections_total":     117,
			},
		},
		"distinct source totals": {
			response: `{
				"scanned": 100, "learned": 4, "ham_count": 83, "spam_count": 17,
				"connections": 92, "control_connections": 11,
				"actions": {
					"reject": 1, "soft reject": 2, "rewrite subject": 3, "add header": 5,
					"greylist": 6, "custom": 7, "discard": 8, "quarantine": 9, "no action": 59
				}
			}`,
			want: map[string]float64{
				"ham_total":                     83,
				"spam_total":                    17,
				"actions_reject_total":          1,
				"actions_soft_reject_total":     2,
				"actions_rewrite_subject_total": 3,
				"actions_add_header_total":      5,
				"actions_greylist_total":        6,
				"actions_custom_total":          7,
				"actions_discard_total":         8,
				"actions_quarantine_total":      9,
				"actions_no_action_total":       59,
				"scanned_total":                 100,
				"learned_total":                 4,
				"connections_total":             92,
				"control_connections_total":     11,
			},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, respond(test.response))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			reader := c.MetricStore().Read()
			for name := range got {
				meta, ok := reader.SeriesMeta(name, nil)
				require.True(t, ok, name)
				assert.Equal(t, metrix.MetricKindCounter, meta.Kind, name)
			}
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
		})
	}
}

func TestCollector_CollectionErrors(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"connection refused": nil,
		"HTTP error":         http.NotFound,
		"invalid JSON":       respond("not JSON"),
		"unrelated JSON":     respond(`{"uptime": 12}`),
		"missing learned":    respond(`{"scanned": 0}`),
		"missing scanned":    respond(`{"learned": 0}`),
		"null learned":       respond(`{"scanned": 0, "learned": null}`),
		"null scanned":       respond(`{"scanned": null, "learned": 0}`),
		"invalid counter":    respond(`{"scanned": 1, "learned": 0, "actions": {"reject": "bad"}}`),
		"invalid scan times": respond(`{"scanned": 1, "learned": 0, "scan_times": "bad"}`),
	}

	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, handler)
			assert.Error(t, c.Check(t.Context()))
			_, err := collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_CanceledRequest(t *testing.T) {
	c := newTestCollector(t, respond(`{"scanned": 0, "learned": 0}`))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)

	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := store.CycleController()
	cycle.BeginCycle()
	assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.NoError(t, c.Check(t.Context()))
}

func TestCollector_Recovery(t *testing.T) {
	responses := make(chan string, 3)
	responses <- `{"scanned": 20, "learned": 3, "actions": {"custom": 4}}`
	responses <- `{"scanned": 99}`
	responses <- `{"scanned": 0, "learned": 0}`
	close(responses)
	c := newTestCollector(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(<-responses))
	})

	first, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	require.Equal(t, 20.0, first["scanned_total"])
	require.Equal(t, 4.0, first["actions_custom_total"])

	_, err = collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	reader := c.MetricStore().Read(metrix.ReadRaw())
	assert.Equal(t, metrix.CollectStatusFailed, reader.CollectMeta().LastAttemptStatus)
	assert.Equal(t, uint64(1), reader.CollectMeta().LastSuccessSeq)
	scanned, ok := reader.Value("scanned_total", nil)
	require.True(t, ok)
	assert.Equal(t, first["scanned_total"], scanned)

	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	want := make(map[string]float64, len(first))
	for name := range first {
		want[name] = 0
	}
	assert.Equal(t, want, got)
}

func respond(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(body))
	}
}

func newTestCollector(t *testing.T, handler http.HandlerFunc) *Collector {
	t.Helper()
	mux := http.NewServeMux()
	if handler != nil {
		mux.HandleFunc("GET /stat", handler)
	}
	srv := httptest.NewServer(mux)
	if handler == nil {
		srv.Close() // Simulate connection refusal on a local ephemeral port.
	} else {
		t.Cleanup(srv.Close)
	}

	c := New()
	c.URL = srv.URL
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}
