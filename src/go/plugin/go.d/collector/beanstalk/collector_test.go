// SPDX-License-Identifier: GPL-3.0-or-later

package beanstalk

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/confopt"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func readFile(t testing.TB, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NotEmpty(t, data)
	return data
}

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
		address  string
		selector string
		wantErr  bool
	}{
		"defaults":         {address: New().Address, selector: "*"},
		"empty selector":   {address: New().Address},
		"no address":       {wantErr: true},
		"invalid selector": {address: New().Address, selector: "[", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			c.TubeSelector = tc.selector
			if tc.wantErr {
				assert.Error(t, c.Init(t.Context()))
			} else {
				assert.NoError(t, c.Init(t.Context()))
			}
			c.Cleanup(t.Context())
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	// Exercise the real socket, command framing, YAML decoders and connection reuse.
	c := New()
	c.Address = serveReplies(t, fixtureReplies(t), false)
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	assert.Equal(t, map[string]map[string]float64{
		"": {
			"current_jobs_ready":       0,
			"current_jobs_buried":      0,
			"current_jobs_urgent":      0,
			"current_jobs_delayed":     0,
			"current_jobs_reserved":    0,
			"total_jobs":               0,
			"job_timeouts":             0,
			"current_tubes":            1,
			"current_connections":      2,
			"current_producers":        0,
			"current_workers":          0,
			"current_waiting":          0,
			"total_connections":        72,
			"cmd_put":                  0,
			"cmd_peek":                 0,
			"cmd_peek_ready":           0,
			"cmd_peek_delayed":         0,
			"cmd_peek_buried":          0,
			"cmd_reserve":              0,
			"cmd_reserve_with_timeout": 0,
			"cmd_touch":                0,
			"cmd_use":                  0,
			"cmd_watch":                0,
			"cmd_ignore":               0,
			"cmd_delete":               0,
			"cmd_release":              0,
			"cmd_bury":                 0,
			"cmd_kick":                 0,
			"cmd_stats":                23619,
			"cmd_stats_job":            0,
			"cmd_stats_tube":           18964,
			"cmd_list_tubes":           317,
			"cmd_list_tube_used":       0,
			"cmd_list_tubes_watched":   0,
			"cmd_pause_tube":           0,
			"binlog_records_written":   0,
			"binlog_records_migrated":  0,
			"rusage_utime":             1602,
			"rusage_stime":             3922,
			"uptime":                   105881,
		},
		"default": {
			"tube_current_jobs_urgent":   0,
			"tube_current_jobs_ready":    0,
			"tube_current_jobs_reserved": 0,
			"tube_current_jobs_delayed":  0,
			"tube_current_jobs_buried":   0,
			"tube_total_jobs":            0,
			"tube_current_using":         2,
			"tube_current_waiting":       0,
			"tube_current_watching":      2,
			"tube_cmd_delete":            0,
			"tube_cmd_pause_tube":        0,
			"tube_pause":                 0,
			"tube_pause_time_left":       0,
		},
	}, samples(c))
}

func TestCollector_Check(t *testing.T) {
	for name, command := range map[string]string{
		"connection refused": "",
		"server error":       "stats",
		"discovery error":    "list-tubes",
		"tube error":         "stats-tube default",
	} {
		t.Run(name, func(t *testing.T) {
			c, srv := testCollector(t, "*")
			if command == "" {
				srv.connectErr = errors.New("connection refused")
			} else {
				srv.replies[command] = "INTERNAL_ERROR\r\n"
			}
			require.Error(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
		})
	}
}

func TestCollector_AbortAndRecover(t *testing.T) {
	c, srv := testCollector(t, "*")
	srv.connectErr = errors.New("connection refused")
	require.ErrorIs(t, collectCycle(t.Context(), c), srv.connectErr)
	srv.connectErr = nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 1, srv.connections)

	srv.replies["stats"] = "INTERNAL_ERROR\r\n"
	require.ErrorContains(t, collectCycle(t.Context(), c), "stats")
	assert.Equal(t, 1, srv.disconnects)
	assert.Equal(t, uint64(1), c.MetricStore().Read().CollectMeta().LastSuccessSeq)

	srv.replies["stats"] = response("uptime: 9")
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, float64(9), samples(c)[""]["uptime"])
	assert.Equal(t, 2, srv.connections)

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 2, srv.disconnects)
}

func TestCollector_CleanupStalledQuit(t *testing.T) {
	c := New()
	c.Address = serveReplies(t, fixtureReplies(t), true)
	c.Timeout = confopt.Duration(time.Minute)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Check(t.Context()))

	// The peer waits for the client to close. Its read deadline expires first
	// if quit uses the configured request timeout.
	c.Cleanup(t.Context())
}

func TestCollector_CanceledTubeQuery(t *testing.T) {
	c, srv := testCollector(t, "*")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv.onTube = cancel
	srv.replies["stats-tube default"] = "INTERNAL_ERROR\r\n"
	require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
}

func TestCollector_NonFiniteDurations(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		body    string
	}{
		"invalid CPU":          {command: "stats", body: "rusage-utime: .nan"},
		"overflow scaling CPU": {command: "stats", body: "rusage-stime: 1.0e+308"},
		"invalid pause":        {command: "stats-tube default", body: "name: default\npause-time-left: .inf"},
	} {
		t.Run(name, func(t *testing.T) {
			c, srv := testCollector(t, "*")
			srv.replies[tc.command] = response(tc.body)
			err := collectCycle(t.Context(), c)
			if tc.command == "stats" {
				require.Error(t, err)
				assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
			} else {
				require.NoError(t, err)
				assert.NotEmpty(t, samples(c)[""])
				assert.NotContains(t, samples(c), "default")
			}
		})
	}
}

func TestCollector_ManyTubes(t *testing.T) {
	// The list-tubes reply has a line for each tube, whether tube_selector selects it or not.
	names := make([]string, 5000)
	for i := range names {
		names[i] = fmt.Sprintf("- tube-%04d", i)
	}
	replies := fixtureReplies(t)
	replies["list-tubes"] = response(strings.Join(names, "\n"))
	replies["stats-tube tube-4999"] = response("name: tube-4999\ncurrent-jobs-ready: 3")

	c := New()
	c.Address = serveReplies(t, replies, false)
	c.TubeSelector = "tube-4999"
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, float64(3), samples(c)["tube-4999"]["tube_current_jobs_ready"])
}

func TestCollector_LateTubeReply(t *testing.T) {
	// The first stats-tube reply arrives after the timeout. Reusing that connection would read it as the
	// reply to the next stats command.
	replies := fixtureReplies(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { listener.Close() })
	lateReplySent := make(chan struct{})
	var delayed atomic.Bool
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				sc := bufio.NewScanner(conn)
				for sc.Scan() {
					command := sc.Text()
					if command == "quit" {
						return
					}
					late := command == "stats-tube default" && delayed.CompareAndSwap(false, true)
					if late {
						time.Sleep(300 * time.Millisecond)
					}
					if _, err := conn.Write([]byte(replies[command])); err != nil {
						return
					}
					if late {
						close(lateReplySent)
					}
				}
			}()
		}
	}()

	c := New()
	c.Address = listener.Addr().String()
	c.Timeout = confopt.Duration(100 * time.Millisecond)
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	require.NoError(t, collectCycle(t.Context(), c))
	assert.NotContains(t, samples(c), "default")
	<-lateReplySent

	require.NoError(t, collectCycle(t.Context(), c))
	values := samples(c)
	assert.Equal(t, float64(105881), values[""]["uptime"])
	assert.Equal(t, float64(2), values["default"]["tube_current_using"])
}

func collectCycle(ctx context.Context, c *Collector) error {
	store, _ := metrix.AsCycleManagedStore(c.MetricStore())
	cycle := store.CycleController()
	cycle.BeginCycle()
	if err := c.Collect(ctx); err != nil {
		cycle.AbortCycle()
		return err
	}
	return cycle.CommitCycleSuccess()
}

func samples(c *Collector) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().Read(metrix.ReadFlatten()).ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
		tube, _ := labels.Get("tube_name")
		if out[tube] == nil {
			out[tube] = make(map[string]float64)
		}
		out[tube][name] = value
	})
	return out
}

// serveReplies serves one connection of a beanstalkd that answers each command with its reply in replies.
func serveReplies(t *testing.T, replies map[string]string, stallQuit bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		sc := bufio.NewScanner(conn)
		for sc.Scan() {
			if sc.Text() == "quit" {
				if stallQuit {
					if err := conn.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
						done <- err
						return
					}
					if sc.Scan() {
						done <- errors.New("unexpected command after quit")
						return
					}
				}
				done <- sc.Err()
				return
			}
			reply, ok := replies[sc.Text()]
			if !ok {
				done <- fmt.Errorf("unexpected command %q", sc.Text())
				return
			}
			if _, err := conn.Write([]byte(reply)); err != nil {
				done <- err
				return
			}
		}
		done <- errors.New("connection closed before quit")
	}()

	t.Cleanup(func() {
		listener.Close()
		select {
		case err := <-done:
			assert.NoError(t, err)
		case <-time.After(3 * time.Second):
			t.Error("daemon did not receive quit")
		}
	})
	return listener.Addr().String()
}

func fixtureReplies(t *testing.T) map[string]string {
	return map[string]string{
		"stats":              string(readFile(t, "testdata/stats.txt")),
		"list-tubes":         string(readFile(t, "testdata/list-tubes.txt")),
		"stats-tube default": string(readFile(t, "testdata/stats-tube-default.txt")),
	}
}

func testCollector(t *testing.T, selector string) (*Collector, *testSocket) {
	t.Helper()
	srv := &testSocket{
		replies: fixtureReplies(t),
	}
	c := New()
	c.TubeSelector = selector
	c.newConn = func(Config, *logger.Logger) beanstalkConn {
		return &beanstalkClient{
			sock: srv,
		}
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, srv
}

func response(body string) string {
	body = "---\n" + body + "\n"
	return fmt.Sprintf("OK %d\r\n%s\r\n", len(body), body)
}

type testSocket struct {
	replies     map[string]string
	commands    []string
	connections int
	disconnects int
	connectErr  error
	onTube      func()
}

func (s *testSocket) Connect() error {
	if s.connectErr != nil {
		return s.connectErr
	}
	s.connections++
	return nil
}

func (s *testSocket) Disconnect() error {
	s.disconnects++
	return nil
}

func (s *testSocket) Command(command string, process socket.Processor) error {
	command = strings.TrimSuffix(command, "\r\n")
	s.commands = append(s.commands, command)
	if command == "quit" {
		return nil
	}
	if strings.HasPrefix(command, "stats-tube ") && s.onTube != nil {
		s.onTube()
	}
	reply, ok := s.replies[command]
	if !ok {
		return fmt.Errorf("unexpected command %q", command)
	}
	sc := bufio.NewScanner(strings.NewReader(reply))
	for sc.Scan() {
		if more, err := process(sc.Bytes()); err != nil || !more {
			return err
		}
	}
	return sc.Err()
}
