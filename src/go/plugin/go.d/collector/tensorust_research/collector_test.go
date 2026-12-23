// SPDX-License-Identifier: GPL-3.0-or-later

package tensorust_research

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sampleTime = "2026-01-01T12:00:00Z"

func TestCollector_PublicSamples(t *testing.T) {
	tests := []struct {
		source     string
		itemFields string
		want       map[string]float64
	}{
		{
			source:     "linkedin-jobs",
			itemFields: `"salary":"$100,000"`,
			want:       map[string]float64{"sample_items": 1, "sample_age": 60, "sample_capped": 0, "salary_disclosed": 1},
		},
		{
			source:     "instagram-posts",
			itemFields: `"likes":15,"comments":null`,
			want:       map[string]float64{"sample_items": 1, "sample_age": 60, "sample_capped": 0, "likes_known": 1, "comments_known": 0, "likes_total": 15},
		},
	}
	for _, tt := range tests {
		t.Run(tt.source, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/"+tt.source, r.URL.Path)
				assert.Equal(t, "netdata", r.URL.Query().Get("channel"))
				assert.Equal(t, "json", r.URL.Query().Get("format"))
				if tt.source == "linkedin-jobs" {
					assert.Equal(t, "engineer & analyst", r.URL.Query().Get("keywords"))
					assert.Equal(t, "New York", r.URL.Query().Get("location"))
				} else {
					assert.Equal(t, "nasa", r.URL.Query().Get("target"))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"items":[{"id":"one","sample_id":"sample","product":%q,"observed_at":%q,%s}],"sample_status":{"id":"sample","product":%q,"observed_at":%q,"item_count":1,"cap_reached":false}}`, tt.source, sampleTime, tt.itemFields, tt.source, sampleTime)
			}))
			defer srv.Close()
			c := New()
			c.Source, c.Keywords, c.Location, c.Target = tt.source, "engineer & analyst", "New York", "nasa"
			c.baseURL = srv.URL + "/"
			c.now = func() time.Time {
				observed, _ := time.Parse(time.RFC3339, sampleTime)
				return observed.Add(time.Minute)
			}
			require.NoError(t, c.Init(t.Context()))
			t.Cleanup(func() { c.Cleanup(t.Context()) })
			require.NoError(t, c.Check(t.Context()))
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			for key, want := range tt.want {
				require.Contains(t, got, key)
				assert.Equal(t, want, got[key], key)
			}
			if tt.source == "instagram-posts" {
				assert.NotContains(t, got, "comments_total")
			}
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
		})
	}
}

func TestCollector_RejectsFailureAndInvalidCoverage(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{http.StatusServiceUnavailable, `{}`},
		{http.StatusOK, `{"items":[],"sample_status":{"id":"sample","product":"instagram-posts","observed_at":"2026-01-01T12:00:00Z","item_count":1,"cap_reached":true}}`},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = io.WriteString(w, tc.body)
		}))
		c := New()
		c.Source, c.Target, c.baseURL = "instagram-posts", "nasa", srv.URL+"/"
		require.NoError(t, c.Init(t.Context()))
		require.Error(t, c.Check(t.Context()))
		_, err := collecttest.CollectScalarSeries(c)
		require.Error(t, err)
		c.Cleanup(t.Context())
		srv.Close()
	}
}

func TestCollector_RequiresExplicitSource(t *testing.T) {
	c := New()
	require.Error(t, c.Init(t.Context()))
	c.Source = "linkedin-jobs"
	require.Error(t, c.Init(t.Context()))
	c.Source = "instagram-posts"
	require.Error(t, c.Init(t.Context()))
}

func TestCollector_PublicFieldsUseCharacterLimit(t *testing.T) {
	c := New()
	c.Source = "linkedin-jobs"
	c.Location = "United States"
	c.Keywords = strings.Repeat("工", 100)
	require.NoError(t, c.validateConfig())
	c.Keywords += "工"
	require.Error(t, c.validateConfig())
	c.Keywords = strings.Repeat("a", 101)
	require.Error(t, c.validateConfig())
	c.Keywords = "engineer\nanalyst"
	require.Error(t, c.validateConfig())
}

func TestCollector_Artifacts(t *testing.T) {
	collecttest.AssertChartTemplateSchema(t, chartTemplateYAML)
	metadata, err := os.ReadFile("metadata.yaml")
	require.NoError(t, err)
	collecttest.AssertMetadataDocumentsChartTemplate(t, metadata, chartTemplateYAML, nil)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml", collecttest.ConfigSchemaCheck{Defaults: true})
}
