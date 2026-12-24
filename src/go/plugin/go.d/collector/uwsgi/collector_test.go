// SPDX-License-Identifier: GPL-3.0-or-later

package uwsgi

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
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
	for name, tc := range map[string]struct {
		address string
		wantErr bool
	}{
		"defaults":   {address: New().Address},
		"no address": {wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			if tc.wantErr {
				assert.Error(t, c.Init(t.Context()))
			} else {
				assert.NoError(t, c.Init(t.Context()))
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for _, file := range []string{"testdata/stats.json", "testdata/stats_no_workers.json"} {
		t.Run(file, func(t *testing.T) {
			c := newTestCollector(t, string(readFile(t, file)))
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	for name, tc := range map[string]struct {
		reply string
		want  map[string]map[string]float64
	}{
		"workers": {
			reply: string(readFile(t, "testdata/stats.json")),
			want: map[string]map[string]float64{
				"": {
					"workers_tx":         1344,
					"workers_requests":   33,
					"workers_harakiris":  1,
					"workers_exceptions": 5,
					"workers_respawns":   3,
				},
				"1": workerSamples("sig", "accepting", map[string]float64{
					"worker_tx":                   720,
					"worker_requests":             18,
					"worker_delta_requests":       0,
					"worker_average_request_time": 2608,
					"worker_harakiris":            1,
					"worker_exceptions":           3,
					"worker_respawns":             2,
					"worker_memory_rss":           0,
					"worker_memory_vsz":           0,
				}),
				"2": workerSamples("busy", "accepting", map[string]float64{
					"worker_tx":                   624,
					"worker_requests":             15,
					"worker_delta_requests":       15,
					"worker_average_request_time": 75921,
					"worker_harakiris":            0,
					"worker_exceptions":           2,
					"worker_respawns":             1,
					"worker_memory_rss":           13623296,
					"worker_memory_vsz":           31399936,
				}),
				// uWSGI has not started this worker yet, and reports it with the ID 0.
				"3": workerSamples("cheap", "not_accepting", idleWorkerValues),
			},
		},
		"no workers": {
			reply: string(readFile(t, "testdata/stats_no_workers.json")),
			want: map[string]map[string]float64{
				"": {
					"workers_tx":         0,
					"workers_requests":   0,
					"workers_harakiris":  0,
					"workers_exceptions": 0,
					"workers_respawns":   0,
				},
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.reply)
			collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
			assert.Equal(t, tc.want, samples(c))
		})
	}

	t.Run("has a chart dimension for each metric", func(t *testing.T) {
		c := newTestCollector(t, string(readFile(t, "testdata/stats.json")))
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})
	})
}

func TestCollector_WorkersNotStarted(t *testing.T) {
	c := newTestCollector(t, `{"workers":[
		{"id":1,"status":"idle","accepting":1},
		{"id":0,"status":"cheap","accepting":0},
		{"id":0,"status":"cheap","accepting":0}
	]}`)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)

	got := samples(c)
	delete(got, "")
	assert.Equal(t, map[string]map[string]float64{
		"1": workerSamples("idle", "accepting", idleWorkerValues),
		"2": workerSamples("cheap", "not_accepting", idleWorkerValues),
		"3": workerSamples("cheap", "not_accepting", idleWorkerValues),
	}, got)
}

func TestCollector_WorkerStatus(t *testing.T) {
	for status, wantActive := range map[string]string{
		"idle":  "idle",
		"busy":  "busy",
		"cheap": "cheap",
		"pause": "pause",
		"sig0":  "sig",
		"sig17": "sig",
		"new":   "",
	} {
		t.Run(status, func(t *testing.T) {
			c := newTestCollector(t, fmt.Sprintf(`{"workers":[{"id":1,"status":%q,"accepting":1}]}`, status))
			_, err := collecttest.CollectScalarSeries(c)
			require.NoError(t, err)
			assert.Equal(t, workerSamples(wantActive, "accepting", idleWorkerValues), samples(c)["1"])
		})
	}
}

func TestCollector_LargeReply(t *testing.T) {
	// uWSGI writes a value on each line, for each thread or async core of each worker.
	core := "{\n\"id\":0,\n\"requests\":0,\n\"static_requests\":0,\n\"in_request\":0,\n\"vars\":[\n\n]\n},\n"
	workers := func(cores int) string {
		return `{"workers":[{"id":1,"requests":5,"cores":[` + strings.Repeat(core, cores) + `{}]}]}`
	}

	t.Run("many cores", func(t *testing.T) {
		c := newTestCollector(t, workers(10_000))
		_, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, 5.0, samples(c)["1"]["worker_requests"])
	})
	t.Run("above the limit", func(t *testing.T) {
		c := newTestCollector(t, workers(maxReplySize/len(core)*2))
		_, err := collecttest.CollectScalarSeries(c)
		assert.ErrorContains(t, err, "larger than 32 MiB")
	})
}

func TestCollector_Timeout(t *testing.T) {
	c := New()
	c.Address = serve(t, func(conn net.Conn) {
		time.Sleep(1200 * time.Millisecond) // longer than the default timeout
		_, _ = io.WriteString(conn, `{"workers":[]}`)
	})
	c.Timeout = confopt.Duration(30 * time.Second)
	require.NoError(t, c.Init(t.Context()))
	assert.NoError(t, c.Check(t.Context()))
}

func TestCollector_Errors(t *testing.T) {
	for name, tc := range map[string]struct {
		reply   string
		wantErr string
	}{
		"no reply":         {reply: "", wantErr: "decode the uWSGI statistics"},
		"incomplete reply": {reply: `{"workers":[`, wantErr: "decode the uWSGI statistics"},
		"wrong value":      {reply: `{"workers":[{"id":1},{"id":"2"}]}`, wantErr: "decode the uWSGI statistics"},
		"Emperor":          {reply: `{"vassals":[]}`, wantErr: "no list of workers"},
		"null workers":     {reply: `{"workers":null}`, wantErr: "no list of workers"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, tc.reply)
			assert.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			_, err := collecttest.CollectScalarSeries(c)
			assert.ErrorContains(t, err, tc.wantErr)
			assert.Empty(t, samples(c))
		})
	}

	t.Run("connection refused", func(t *testing.T) {
		c := New()
		c.Address = unusedAddress(t)
		require.NoError(t, c.Init(t.Context()))
		assert.ErrorContains(t, c.Check(t.Context()), "read the uWSGI statistics")
		_, err := collecttest.CollectScalarSeries(c)
		assert.ErrorContains(t, err, "read the uWSGI statistics")
	})

	t.Run("canceled", func(t *testing.T) {
		c := newTestCollector(t, string(readFile(t, "testdata/stats.json")))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
		assert.ErrorIs(t, c.Collect(ctx), context.Canceled)
	})

	t.Run("canceled during the read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		c := New()
		c.Address = serve(t, func(net.Conn) { cancel() })
		require.NoError(t, c.Init(t.Context()))
		assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	})
}

var idleWorkerValues = map[string]float64{
	"worker_tx":                   0,
	"worker_requests":             0,
	"worker_delta_requests":       0,
	"worker_average_request_time": 0,
	"worker_harakiris":            0,
	"worker_exceptions":           0,
	"worker_respawns":             0,
	"worker_memory_rss":           0,
	"worker_memory_vsz":           0,
}

// workerSamples adds the states of a worker to its values, with only the given ones active.
func workerSamples(status, requestHandling string, values map[string]float64) map[string]float64 {
	out := map[string]float64{
		"worker_status=idle":                           0,
		"worker_status=busy":                           0,
		"worker_status=cheap":                          0,
		"worker_status=pause":                          0,
		"worker_status=sig":                            0,
		"worker_request_handling_status=accepting":     0,
		"worker_request_handling_status=not_accepting": 0,
	}
	if status != "" {
		out["worker_status="+status] = 1
	}
	out["worker_request_handling_status="+requestHandling] = 1
	for name, value := range values {
		out[name] = value
	}
	return out
}

// samples returns the values by worker ID, with the server values under "". The name of a state is "metric=state".
func samples(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(
		func(name string, labels metrix.LabelView, value float64) {
			workerID, _ := labels.Get("worker_id")
			if state, ok := labels.Get(name); ok {
				name += "=" + state
			}
			if out[workerID] == nil {
				out[workerID] = make(map[string]float64)
			}
			out[workerID][name] = value
		})
	return out
}

func newTestCollector(t *testing.T, reply string) *Collector {
	t.Helper()
	c := New()
	c.Address = serveStats(t, reply)
	c.Timeout = confopt.Duration(30 * time.Second) // for large replies on slow machines
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c
}

// serveStats sends the reply to each connection and closes it, like the uWSGI Stats Server.
func serveStats(t *testing.T, reply string) string {
	t.Helper()
	return serve(t, func(conn net.Conn) { _, _ = io.WriteString(conn, reply) })
}

// serve calls handle for each connection, and then closes it.
func serve(t *testing.T, handle func(net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				handle(conn)
			}()
		}
	}()

	return listener.Addr().String()
}

func unusedAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	address := listener.Addr().String()
	require.NoError(t, listener.Close())
	return address
}

func readFile(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(name)
	require.NoError(t, err)
	return data
}
