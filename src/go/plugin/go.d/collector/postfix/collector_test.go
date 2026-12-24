// SPDX-License-Identifier: GPL-3.0-or-later

package postfix

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	cfgJSON := readFile(t, "testdata/config.json")
	cfgYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, New(), cfgJSON, cfgYAML)
}

func TestArtifacts(t *testing.T) {
	c := New()
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["postfix"], c.Config)
	collecttest.AssertConfigSchemaMatchesMetadataWith(t, "config_schema.json", "metadata.yaml",
		collecttest.ConfigSchemaCheck{
			Defaults: true,
		})
	collecttest.AssertChartTemplateSchema(t, c.ChartTemplateYAML())
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), c.ChartTemplateYAML(), nil)
}

func TestCollector_Init(t *testing.T) {
	for name, path := range map[string]string{
		"empty path":        "",
		"command not found": "postqueue!!!",
		"missing file":      filepath.Join(t.TempDir(), "postqueue"),
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.BinaryPath = path
			assert.Error(t, c.Init(t.Context()))
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Cleanup(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	c.exec = &mockPostqueue{
		output: []byte("Mail queue is empty"),
	}
	require.NoError(t, c.Check(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
}

func TestCollector_Collect(t *testing.T) {
	tests := map[string]struct {
		output []byte
		want   map[string]metrix.SampleValue
	}{
		"queued mail": {
			output: readFile(t, "testdata/postqueue.txt"),
			want:   map[string]metrix.SampleValue{"queued_emails": 12991, "queue_size_kib": 132422},
		},
		"empty queue": {
			output: []byte("Mail queue is empty\n"),
			want:   map[string]metrix.SampleValue{"queued_emails": 0, "queue_size_kib": 0},
		},
		"last nonempty line": {
			output: []byte("queue listing\n  -- 27 Kbytes in 1 Request.\n \n"),
			want:   map[string]metrix.SampleValue{"queued_emails": 1, "queue_size_kib": 27},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			c := New()
			pq := &mockPostqueue{
				output: test.output,
			}
			c.exec = pq

			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			assert.Equal(t, 1, pq.calls)

			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
			assert.Equal(t, 2, pq.calls)
			collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_CollectFailure(t *testing.T) {
	for name, failure := range map[string]mockPostqueue{
		"command failed":    {output: []byte("Mail queue is empty"), err: errors.New("postqueue failed")},
		"no output":         {},
		"unexpected output": {output: []byte("private-queue-entry")},
		"invalid size":      {output: []byte("-- private-queue-entry Kbytes in 3 Requests.")},
		"invalid count":     {output: []byte("-- 17 Kbytes in private-queue-entry Requests.")},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.exec = &failure
			require.Error(t, c.Check(t.Context()))

			c.exec = &mockPostqueue{
				output: []byte("-- 17 Kbytes in 3 Requests."),
			}
			require.NoError(t, c.Check(t.Context()))
			previous, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			require.NotEmpty(t, previous)

			c.exec = &failure
			_, err = collecttest.CollectScalarSeries(c)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "private-queue-entry")
			if failure.err != nil {
				assert.ErrorIs(t, err, failure.err)
			}
			for metric := range previous {
				_, ok := c.MetricStore().Read().Value(metric, nil)
				assert.False(t, ok, "stale reading for %s", metric)
			}

			c.exec = &mockPostqueue{
				output: []byte("Mail queue is empty"),
			}
			got, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, map[string]metrix.SampleValue{"queued_emails": 0, "queue_size_kib": 0}, got)
		})
	}
}

func TestCollector_FirstPollFailure(t *testing.T) {
	c := New()
	pq := &mockPostqueue{
		output: []byte("-- 17 Kbytes in 3 Requests."),
	}
	c.exec = pq
	require.NoError(t, c.Check(t.Context()))

	pq.output = nil
	_, err := collecttest.CollectScalarSeries(c)
	require.Error(t, err)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	pq.output = []byte("-- 4 Kbytes in 1 Request.")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, map[string]metrix.SampleValue{"queued_emails": 1, "queue_size_kib": 4}, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
}

func TestCollector_CanceledDuringCommand(t *testing.T) {
	for name, run := range map[string]func(*Collector, context.Context) error{
		"check":   (*Collector).Check,
		"collect": (*Collector).Collect,
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			c := New()
			c.exec = &mockPostqueue{
				output: []byte("Mail queue is empty"),
				cancel: cancel,
			}
			assert.ErrorIs(t, run(c, ctx), context.Canceled)
		})
	}
}

type mockPostqueue struct {
	output []byte
	err    error
	calls  int
	cancel context.CancelFunc
}

func (m *mockPostqueue) list(context.Context) ([]byte, error) {
	m.calls++
	if m.cancel != nil {
		m.cancel()
	}
	return m.output, m.err
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}
