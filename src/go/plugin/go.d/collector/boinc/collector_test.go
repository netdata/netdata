// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/socket"
)

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return data
}

func TestCollector_ConfigurationSerialize(t *testing.T) {
	dataJSON := readFile(t, "testdata/config.json")
	dataYAML := readFile(t, "testdata/config.yaml")
	collecttest.TestConfigurationSerialize(t, &Collector{}, dataJSON, dataYAML)
}

func TestCollector_Init(t *testing.T) {
	c := New()
	c.Cleanup(t.Context())
	require.NoError(t, c.Init(t.Context()))
	c.Address = ""
	assert.ErrorContains(t, c.Init(t.Context()), "address")
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		address   string
		wantCalls []string
	}{
		"localhost": {
			address:   "localhost:31416",
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
		"IPv6 loopback": {
			address:   "[::1]:31416",
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
		"remote": {
			address:   "boinc.example:31416",
			wantCalls: []string{"connect", "auth1", "auth2", "get_results", "disconnect"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sock := &mockSocket{
				reply: string(readFile(t, "testdata/get_results_no_tasks.xml")),
			}
			c := newTestCollector(t, sock, tc.address)
			require.NoError(t, c.Check(t.Context()))
			assert.Zero(t, c.MetricStore().Read().CollectMeta().LastAttemptSeq)
			c.Cleanup(t.Context())
			c.Cleanup(t.Context())
			assert.Equal(t, tc.wantCalls, sock.calls)
		})
	}
}

func TestCollector_Collect(t *testing.T) {
	sock := &mockSocket{
		reply: string(readFile(t, "testdata/get_results_no_tasks.xml")),
	}
	c := newTestCollector(t, sock, "127.0.0.1:31416")
	require.NoError(t, c.Check(t.Context()))

	empty := sock.reply
	sock.reply = string(readFile(t, "testdata/get_results.xml"))
	want := map[string]float64{
		"tasks_total":                     118,
		"tasks_active":                    14,
		"task_state_new":                  0,
		"task_state_downloading":          0,
		"task_state_downloaded":           110,
		"task_state_compute_error":        0,
		"task_state_uploading":            0,
		"task_state_uploaded":             8,
		"task_state_aborted":              0,
		"task_state_upload_failed":        0,
		"active_task_state_uninitialized": 0,
		"active_task_state_executing":     11,
		"active_task_state_abort_pending": 0,
		"active_task_state_quit_pending":  0,
		"active_task_state_suspended":     3,
		"active_task_state_copy_pending":  0,
		"scheduler_state_uninitialized":   0,
		"scheduler_state_preempted":       3,
		"scheduler_state_scheduled":       11,
	}
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	collecttest.AssertChartCoverage(t, c, collecttest.ChartCoverageExpectation{})

	// The next complete reply has no tasks. Every previous count must be reset.
	sock.reply = empty
	for metric := range want {
		want[metric] = 0
	}
	got, err = collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	c.Cleanup(t.Context())
	assert.Equal(t, []string{"connect", "get_results", "get_results", "get_results", "disconnect"}, sock.calls)
}

func TestCollector_IndependentTaskStates(t *testing.T) {
	// The first task has both states at zero. Only the scheduler is uninitialized on the second.
	// Uncharted codes still contribute to the totals.
	const reply = `<boinc_gui_rpc_reply>
<results>
  <result><state>3</state>
    <active_task><active_task_state>0</active_task_state><scheduler_state>0</scheduler_state></active_task>
  </result>
  <result><state>7</state>
    <active_task><active_task_state>5</active_task_state><scheduler_state>0</scheduler_state></active_task>
  </result>
  <result><state>7</state>
    <active_task><active_task_state>2</active_task_state><scheduler_state>2</scheduler_state></active_task>
  </result>
  <result><state>-1</state>
    <active_task><active_task_state>99</active_task_state><scheduler_state>-1</scheduler_state></active_task>
  </result>
  <result><state>0</state></result>
</results>
</boinc_gui_rpc_reply>`
	c := newTestCollector(t, &mockSocket{
		reply: reply,
	}, "localhost:31416")
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	for name, value := range got {
		if value == 0 {
			delete(got, name)
		}
	}
	assert.Equal(t, map[string]float64{
		"tasks_total":                     5,
		"tasks_active":                    4,
		"task_state_new":                  1,
		"task_state_compute_error":        1,
		"task_state_upload_failed":        2,
		"active_task_state_uninitialized": 1,
		"active_task_state_abort_pending": 1,
		"scheduler_state_uninitialized":   2,
		"scheduler_state_scheduled":       1,
	}, got)
}

func TestCollector_Failures(t *testing.T) {
	for name, tc := range map[string]struct {
		sock      mockSocket
		wantErr   string
		wantCalls []string
	}{
		"connect": {
			sock: mockSocket{
				connectErr: errors.New("connection refused"),
			},
			wantErr:   "connection refused",
			wantCalls: []string{"connect"},
		},
		"authenticate": {
			sock: mockSocket{
				unauthorized: true,
			},
			wantErr:   "unauthorized",
			wantCalls: []string{"connect", "auth1", "auth2", "disconnect"},
		},
		"get results": {
			sock: mockSocket{
				reply: "<boinc_gui_rpc_reply>\n<error>busy</error>\n</boinc_gui_rpc_reply>",
			},
			wantErr:   "busy",
			wantCalls: []string{"connect", "auth1", "auth2", "get_results", "disconnect"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &tc.sock, "boinc.example:31416")
			require.ErrorContains(t, c.Check(t.Context()), tc.wantErr)
			assert.Equal(t, tc.wantCalls, tc.sock.calls)
			tc.sock.calls = nil
			_, err := collecttest.CollectScalarSeries(c)
			require.ErrorContains(t, err, tc.wantErr)
			assert.Equal(t, tc.wantCalls, tc.sock.calls)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Reconnect(t *testing.T) {
	sock := &mockSocket{
		reply: string(readFile(t, "testdata/get_results.xml")),
	}
	c := newTestCollector(t, sock, "boinc.example:31416")
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	before := c.MetricStore().Read().CollectMeta()

	sock.reply = "invalid"
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "get results")
	assert.Equal(t, before.LastSuccessSeq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	_, fresh := c.MetricStore().Read().Value("tasks_total", nil)
	assert.False(t, fresh)

	sock.reply = string(readFile(t, "testdata/get_results_no_tasks.xml"))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Contains(t, got, "tasks_total")
	assert.Zero(t, got["tasks_total"])
	c.Cleanup(t.Context())
	assert.Equal(t, []string{
		"connect", "auth1", "auth2", "get_results", "get_results", "disconnect",
		"connect", "auth1", "auth2", "get_results", "disconnect",
	}, sock.calls)
}

func TestCollector_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sock := &mockSocket{
		reply:     string(readFile(t, "testdata/get_results_no_tasks.xml")),
		onResults: cancel,
	}
	c := newTestCollector(t, sock, "localhost:31416")
	managed, ok := metrix.AsCycleManagedStore(c.MetricStore())
	require.True(t, ok)
	cycle := managed.CycleController()
	cycle.BeginCycle()
	require.ErrorIs(t, c.Collect(ctx), context.Canceled)
	cycle.AbortCycle()
	assert.Zero(t, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	assert.ErrorIs(t, c.Check(ctx), context.Canceled)
	assert.Equal(t, []string{"connect", "get_results"}, sock.calls)
}

func newTestCollector(t *testing.T, sock *mockSocket, address string) *Collector {
	t.Helper()
	c := New()
	c.Address = address
	c.newConn = func(cfg Config, log *logger.Logger) boincConn {
		return &boincClient{
			Logger:   log,
			password: cfg.Password,
			conn:     sock,
		}
	}
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	return c
}

// mockSocket feeds line-oriented replies to the real GUI RPC client.
type mockSocket struct {
	reply        string
	connectErr   error
	unauthorized bool
	onResults    func()
	calls        []string
}

func (s *mockSocket) Connect() error {
	s.calls = append(s.calls, "connect")
	return s.connectErr
}

func (s *mockSocket) Disconnect() error {
	s.calls = append(s.calls, "disconnect")
	return nil
}

func (s *mockSocket) Command(command string, process socket.Processor) error {
	var reply string
	switch {
	case strings.Contains(command, "<auth1>"):
		s.calls = append(s.calls, "auth1")
		reply = "<boinc_gui_rpc_reply>\n<nonce>test</nonce>\n</boinc_gui_rpc_reply>"
	case strings.Contains(command, "<auth2>"):
		s.calls = append(s.calls, "auth2")
		reply = "<boinc_gui_rpc_reply>\n<authorized/>\n</boinc_gui_rpc_reply>"
		if s.unauthorized {
			reply = "<boinc_gui_rpc_reply>\n<unauthorized/>\n</boinc_gui_rpc_reply>"
		}
	case strings.Contains(command, "<get_results><active_only>0</active_only>"):
		s.calls = append(s.calls, "get_results")
		if s.onResults != nil {
			s.onResults()
		}
		reply = s.reply
	default:
		return errors.New("unexpected command")
	}
	for line := range strings.Lines(reply) {
		if more, err := process([]byte(line)); err != nil || !more {
			return err
		}
	}
	return nil
}
