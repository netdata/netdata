// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestCollector_ConfigurationSerialize(t *testing.T) {
	collecttest.TestConfigurationSerialize(
		t,
		&Collector{},
		readFile(t, "testdata/config.json"),
		readFile(t, "testdata/config.yaml"),
	)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())

	c = New()
	c.Address = ""
	assert.Error(t, c.Init(t.Context()))
	c.Cleanup(t.Context())
}

func TestArtifacts(t *testing.T) {
	c := New()
	template := c.ChartTemplateYAML()
	collecttest.AssertChartTemplateSchema(t, template)
	collecttest.NewChartEngine(t, c)
	collecttest.AssertMetadataDocumentsChartTemplate(t, readFile(t, "metadata.yaml"), template, map[string][]string{
		"worker_status":                  workerStatuses,
		"worker_request_handling_status": requestHandlingStatuses,
	})

	// The form enables retries by default. File jobs must opt in.
	collecttest.AssertConfigSchemaDefaults(t, collectorapi.DefaultRegistry["uwsgi"], c.Config, "autodetection_retry")
}

func TestCollector_Check(t *testing.T) {
	for _, file := range []string{"testdata/stats.json", "testdata/stats_no_workers.json"} {
		t.Run(file, func(t *testing.T) {
			c := newTestCollector(t, &mockConn{data: readFile(t, file)})
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, test := range map[string]struct {
		data []byte
		want map[string]float64
	}{
		"distinct worker counters and gauges": {
			data: []byte(`{"workers":[
				{"id":2,"requests":21,"delta_requests":22,"exceptions":23,"harakiri_count":24,"rss":25,"vsz":26,
				 "respawn_count":27,"tx":28,"avg_rt":29,"status":"busy","accepting":1},
				{"id":1,"requests":11,"delta_requests":12,"exceptions":13,"harakiri_count":14,"rss":15,"vsz":16,
				 "respawn_count":17,"tx":18,"avg_rt":19,"status":"idle","accepting":0}
			]}`),
			want: map[string]float64{
				"workers_tx":         46,
				"workers_requests":   32,
				"workers_harakiris":  38,
				"workers_exceptions": 36,
				"workers_respawns":   44,

				`worker_tx{worker_id="1"}`:                           18,
				`worker_requests{worker_id="1"}`:                     11,
				`worker_delta_requests{worker_id="1"}`:               12,
				`worker_average_request_time{worker_id="1"}`:         19,
				`worker_harakiris{worker_id="1"}`:                    14,
				`worker_exceptions{worker_id="1"}`:                   13,
				`worker_respawns{worker_id="1"}`:                     17,
				`worker_memory_rss{worker_id="1"}`:                   15,
				`worker_memory_vsz{worker_id="1"}`:                   16,
				`worker_status{worker_id="1",worker_status="idle"}`:  1,
				`worker_status{worker_id="1",worker_status="busy"}`:  0,
				`worker_status{worker_id="1",worker_status="cheap"}`: 0,
				`worker_status{worker_id="1",worker_status="pause"}`: 0,
				`worker_status{worker_id="1",worker_status="sig"}`:   0,

				`worker_request_handling_status{worker_id="1",worker_request_handling_status="accepting"}`:     0,
				`worker_request_handling_status{worker_id="1",worker_request_handling_status="not_accepting"}`: 1,

				`worker_tx{worker_id="2"}`:                           28,
				`worker_requests{worker_id="2"}`:                     21,
				`worker_delta_requests{worker_id="2"}`:               22,
				`worker_average_request_time{worker_id="2"}`:         29,
				`worker_harakiris{worker_id="2"}`:                    24,
				`worker_exceptions{worker_id="2"}`:                   23,
				`worker_respawns{worker_id="2"}`:                     27,
				`worker_memory_rss{worker_id="2"}`:                   25,
				`worker_memory_vsz{worker_id="2"}`:                   26,
				`worker_status{worker_id="2",worker_status="idle"}`:  0,
				`worker_status{worker_id="2",worker_status="busy"}`:  1,
				`worker_status{worker_id="2",worker_status="cheap"}`: 0,
				`worker_status{worker_id="2",worker_status="pause"}`: 0,
				`worker_status{worker_id="2",worker_status="sig"}`:   0,

				`worker_request_handling_status{worker_id="2",worker_request_handling_status="accepting"}`:     1,
				`worker_request_handling_status{worker_id="2",worker_request_handling_status="not_accepting"}`: 0,
			},
		},
		"no workers": {
			data: readFile(t, "testdata/stats_no_workers.json"),
			want: map[string]float64{
				"workers_tx":         0,
				"workers_requests":   0,
				"workers_harakiris":  0,
				"workers_exceptions": 0,
				"workers_respawns":   0,
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &mockConn{data: test.data})
			got, err := collecttest.CollectScalarSeries(c, metrix.ReadFlatten())
			require.NoError(t, err)
			assert.Equal(t, test.want, got)
		})
	}
}

func TestCollector_WorkerStates(t *testing.T) {
	for _, status := range []string{"cheap", "pause", "sig", "unknown"} {
		t.Run(status, func(t *testing.T) {
			data := fmt.Sprintf(`{"workers":[{"id":7,"status":%q,"accepting":2}]}`, status)
			c := newTestCollector(t, &mockConn{data: []byte(data)})
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)

			r := c.MetricStore().Read()
			labels := metrix.Labels{"worker_id": "7"}
			state, ok := r.StateSet("worker_status", labels)
			require.True(t, ok)
			assert.Equal(t, map[string]bool{
				"idle":  false,
				"busy":  false,
				"cheap": status == "cheap",
				"pause": status == "pause",
				"sig":   status == "sig",
			}, state.States)
			handling, ok := r.StateSet("worker_request_handling_status", labels)
			require.True(t, ok)
			assert.Equal(t, map[string]bool{"accepting": false, "not_accepting": false}, handling.States)
		})
	}
}

func TestCollector_Failures(t *testing.T) {
	for name, conn := range map[string]*mockConn{
		"socket error":    {err: errors.New("connection failed")},
		"empty response":  {},
		"malformed JSON":  {data: []byte(`{"workers":[`)},
		"missing workers": {data: []byte(`{}`)},
		"null workers":    {data: []byte(`{"workers":null}`)},
		"invalid worker":  {data: []byte(`{"workers":[{"id":1},{"id":"bad"}]}`)},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, conn)
			require.Error(t, c.Check(t.Context()))
			collectFailure(t, c, t.Context())
		})
	}
}

func TestCollector_Canceled(t *testing.T) {
	c := newTestCollector(t, &mockConn{data: readFile(t, "testdata/stats.json")})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.ErrorIs(t, collectFailure(t, c, ctx), context.Canceled)
}

func collectFailure(t *testing.T, c *Collector, ctx context.Context) error {
	t.Helper()
	store, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	before := store.Read().CollectMeta()
	cycle := store.CycleController()
	cycle.BeginCycle()
	err := c.Collect(ctx)
	cycle.AbortCycle()
	require.Error(t, err)
	after := store.Read().CollectMeta()
	assert.Equal(t, metrix.CollectStatusFailed, after.LastAttemptStatus)
	assert.Equal(t, before.LastSuccessSeq, after.LastSuccessSeq)
	return err
}

func newTestCollector(t *testing.T, conn *mockConn) *Collector {
	t.Helper()
	c := New()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	c.conn = conn
	return c
}

type mockConn struct {
	data []byte
	err  error
}

func (m *mockConn) queryStats() ([]byte, error) { return m.data, m.err }

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
