// SPDX-License-Identifier: GPL-3.0-or-later

package gearman

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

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

func TestCollector_Collect(t *testing.T) {
	// Exercise the real socket, the reply framing and connection reuse.
	c := New()
	c.Address = serveConnections(t, fixtureReplies(t))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	require.NoError(t, c.Check(t.Context()))
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
	collecttest.CollectPlan(t, c, collecttest.NewChartEngine(t, c))
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	assert.Equal(t, map[string]map[string]float64{
		"": {
			"jobs_running": 3, "jobs_waiting": 29,
			"priority_high": 7, "priority_normal": 8, "priority_low": 14,
		},
		"resize_image": {
			"function_jobs_running": 1, "function_jobs_waiting": 8, "function_workers_available": 2,
			"function_priority_high": 4, "function_priority_normal": 3, "function_priority_low": 1,
		},
		"generate_report": {
			"function_jobs_running": 0, "function_jobs_waiting": 7, "function_workers_available": 1,
			"function_priority_high": 1, "function_priority_normal": 0, "function_priority_low": 6,
		},
		"send_email": {
			"function_jobs_running": 2, "function_jobs_waiting": 14, "function_workers_available": 3,
			"function_priority_high": 2, "function_priority_normal": 5, "function_priority_low": 7,
		},
	}, samples(c))
}

func TestCollector_FunctionNames(t *testing.T) {
	// gearmand accepts any function name, also one that looks like another part of the protocol.
	for name, tc := range map[string]struct {
		function  string
		wantLabel string
	}{
		"starts with ERR":          {function: "ERROR_report", wantLabel: "ERROR_report"},
		"starts with an ERR word":  {function: "ERR report", wantLabel: "ERR_report"},
		"starts with a dot":        {function: ".hidden", wantLabel: ".hidden"},
		"is a dot":                 {function: ".", wantLabel: "."},
		"contains a tab":           {function: "a\tb", wantLabel: "a_b"},
		"contains numbers":         {function: "a 1 2 3", wantLabel: "a_1_2_3"},
		"contains only spaces":     {function: "  ", wantLabel: "_"},
		"contains a line break":    {function: "a\nb", wantLabel: "b"},
		"surrounded by whitespace": {function: " a ", wantLabel: "a"},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := testCollector(t, map[string]string{
				"status":         reply(tc.function+"\t4\t3\t1", "other\t1\t0\t1"),
				"prioritystatus": reply(tc.function+"\t0\t1\t2\t1", "other\t0\t1\t0\t1"),
			})
			require.NoError(t, collectCycle(t.Context(), c))

			values := samples(c)
			assert.Equal(t, map[string]float64{
				"function_jobs_running": 3, "function_jobs_waiting": 1, "function_workers_available": 1,
				"function_priority_high": 0, "function_priority_normal": 1, "function_priority_low": 2,
			}, values[tc.wantLabel])
			assert.Equal(t, map[string]float64{
				"jobs_running": 3, "jobs_waiting": 2,
				"priority_high": 0, "priority_normal": 2, "priority_low": 2,
			}, values[""])
		})
	}
}

func TestCollector_FailedQuery(t *testing.T) {
	for name, tc := range map[string]struct {
		command string
		reply   string
		wantErr string
	}{
		"status not supported": {
			command: "status",
			reply:   "ERR UNKNOWN_COMMAND Unknown+server+commandstatus\r\n",
			wantErr: "command 'status': ERR UNKNOWN_COMMAND",
		},
		"prioritystatus not supported": {
			command: "prioritystatus",
			reply:   "ERR UNKNOWN_COMMAND Unknown+server+commandprioritystatus\r\n",
			wantErr: "command 'prioritystatus': ERR UNKNOWN_COMMAND",
		},
		"status incomplete": {
			command: "status",
			reply:   "new\t4\t2\t1\n",
			wantErr: "command 'status': connection closed",
		},
		"prioritystatus incomplete": {
			command: "prioritystatus",
			wantErr: "command 'prioritystatus': connection closed",
		},
		"status count invalid": {
			command: "status",
			reply:   reply("new\t4\t2\tmany"),
			wantErr: `function "new": available workers count`,
		},
		"prioritystatus count invalid": {
			command: "prioritystatus",
			reply:   reply("new\t7\t\t3\t1"),
			wantErr: `function "new": normal count`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			c, srv := testCollector(t, fixtureReplies(t))
			valid := srv.replies[tc.command]

			srv.replies[tc.command] = tc.reply
			require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)

			srv.replies[tc.command] = valid
			require.NoError(t, collectCycle(t.Context(), c))
			before := samples(c, metrix.ReadRaw())

			// A failed collection publishes nothing, not even the reply that succeeded.
			srv.replies["status"] = reply("new\t1\t1\t1")
			srv.replies[tc.command] = tc.reply
			require.ErrorContains(t, collectCycle(t.Context(), c), tc.wantErr)
			assert.Empty(t, samples(c))
			assert.Equal(t, before, samples(c, metrix.ReadRaw()))

			// Each failed query closed its connection.
			srv.replies[tc.command] = valid
			require.NoError(t, collectCycle(t.Context(), c))
			assert.Equal(t, 3, srv.connections)
			assert.Equal(t, 2, srv.disconnects)
		})
	}
}

func TestCollector_ReplyLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		functions int
		wantErr   string
	}{
		"below the limit": {functions: 9999},
		"at the limit":    {functions: 10000, wantErr: "command 'status': read line limit exceeded"},
	} {
		t.Run(name, func(t *testing.T) {
			rows := make([]string, tc.functions)
			for i := range rows {
				rows[i] = fmt.Sprintf("function_%d\t1\t0\t1", i)
			}

			c := New()
			c.Address = serveConnections(t, map[string]string{
				"status":         reply(rows...),
				"prioritystatus": reply(),
			})
			t.Cleanup(func() { c.Cleanup(context.Background()) })
			require.NoError(t, c.Init(t.Context()))

			err := c.Check(t.Context())
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestCollector_FailedConnection(t *testing.T) {
	c, srv := testCollector(t, fixtureReplies(t))
	srv.connectErr = errors.New("connection refused")
	require.ErrorIs(t, c.Check(t.Context()), srv.connectErr)
	require.ErrorIs(t, collectCycle(t.Context(), c), srv.connectErr)

	srv.connectErr = nil
	require.NoError(t, collectCycle(t.Context(), c))
	assert.Equal(t, 1, srv.connections)

	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	assert.Equal(t, 1, srv.disconnects)
}

func TestCollector_ServerRestart(t *testing.T) {
	// gearmand stops in the middle of a reply, and accepts the next connection.
	interrupted := fixtureReplies(t)
	interrupted["prioritystatus"] = "resize_image\t4\t3"

	c := New()
	c.Address = serveConnections(t, interrupted, fixtureReplies(t))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))

	require.ErrorContains(t, collectCycle(t.Context(), c), "connection closed before the end of the reply")
	require.NoError(t, collectCycle(t.Context(), c))
}

func TestCollector_Canceled(t *testing.T) {
	for name, statusReply := range map[string]string{
		"command completes": reply("resize\t4\t3\t1"),
		"command fails":     "",
	} {
		t.Run(name, func(t *testing.T) {
			c, srv := testCollector(t, map[string]string{
				"status":         statusReply,
				"prioritystatus": reply(),
			})
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			srv.onCommand = cancel
			require.ErrorIs(t, collectCycle(ctx, c), context.Canceled)
			assert.Equal(t, []string{"status"}, srv.commands)
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
		})
	}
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

// samples returns the values by function name, with the server values under "".
func samples(c *Collector, opts ...metrix.ReadOption) map[string]map[string]float64 {
	out := make(map[string]map[string]float64)
	c.MetricStore().
		Read(append(opts, metrix.ReadFlatten())...).
		ForEachSeries(func(name string, labels metrix.LabelView, value float64) {
			functionName, _ := labels.Get("function_name")
			if out[functionName] == nil {
				out[functionName] = make(map[string]float64)
			}
			out[functionName][name] = value
		})
	return out
}

func fixtureReplies(t *testing.T) map[string]string {
	return map[string]string{
		"status":         string(readFile(t, "testdata/status.txt")),
		"prioritystatus": string(readFile(t, "testdata/priority-status.txt")),
	}
}

func reply(rows ...string) string {
	return strings.Join(append(rows, "."), "\n") + "\n"
}

// serveConnections serves one connection after another. Each answers the commands with its replies, and closes after a
// reply without the final dot.
func serveConnections(t *testing.T, connections ...map[string]string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })

	go func() {
		for _, replies := range connections {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			sc := bufio.NewScanner(conn)
			for sc.Scan() {
				reply := replies[sc.Text()]
				if _, err := conn.Write([]byte(reply)); err != nil || !strings.HasSuffix(reply, "\n.\n") {
					break
				}
			}
			_ = conn.Close()
		}
	}()

	return listener.Addr().String()
}

func testCollector(t *testing.T, replies map[string]string) (*Collector, *testSocket) {
	t.Helper()
	srv := &testSocket{
		replies: replies,
	}
	c := New()
	c.newConn = func(Config) gearmanConn {
		return &gearmanClient{
			sock: srv,
		}
	}
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, srv
}

// testSocket passes the lines of a reply to the client as the real socket does.
type testSocket struct {
	replies     map[string]string
	commands    []string
	connections int
	disconnects int
	connectErr  error
	onCommand   func()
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
	command = strings.TrimSuffix(command, "\n")
	s.commands = append(s.commands, command)
	if s.onCommand != nil {
		s.onCommand()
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
