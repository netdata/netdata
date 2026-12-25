// SPDX-License-Identifier: GPL-3.0-or-later

package boinc

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/dyncfg"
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
	for name, tc := range map[string]struct {
		address string
		wantErr string
	}{
		"default address": {
			address: New().Address,
		},
		"empty address": {
			wantErr: "config validation: address is not set",
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := New()
			c.Address = tc.address
			err := c.Init(t.Context())
			if tc.wantErr == "" {
				assert.NoError(t, err)
			} else {
				assert.EqualError(t, err, tc.wantErr)
			}
		})
	}
}

func TestCollector_Check(t *testing.T) {
	for name, tc := range map[string]struct {
		remote    bool
		wantCalls []string
	}{
		"local connection": {
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
		"connection from another address": {
			remote:    true,
			wantCalls: []string{"connect", "get_results", "auth1", "auth2", "get_results", "disconnect"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			sock := &mockSocket{
				remote: tc.remote,
				reply:  string(readFile(t, "testdata/get_results_no_tasks.xml")),
			}
			c := newTestCollector(t, sock, mockPassword)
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
	c := newTestCollector(t, sock, "")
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
	}, "")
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
	authCalls := []string{"connect", "get_results", "auth1", "auth2", "disconnect"}

	for name, tc := range map[string]struct {
		sock          mockSocket
		password      string
		wantErr       string
		wantPublicErr bool
		wantCalls     []string
	}{
		"connection refused": {
			sock: mockSocket{
				connectErr: errors.New("connection refused"),
			},
			wantErr:   "connect to the BOINC client: connection refused",
			wantCalls: []string{"connect"},
		},
		"no password": {
			sock: mockSocket{
				remote: true,
			},
			wantErr:       "the BOINC client requires a GUI RPC password, and none is set",
			wantPublicErr: true,
			wantCalls:     authCalls,
		},
		"wrong password": {
			sock: mockSocket{
				remote: true,
			},
			password:      "synthetic-wrong-pass",
			wantErr:       "the BOINC client rejected the GUI RPC password",
			wantPublicErr: true,
			wantCalls:     authCalls,
		},
		"error reply": {
			sock: mockSocket{
				reply: "<boinc_gui_rpc_reply>\n<error>busy</error>\n</boinc_gui_rpc_reply>\n",
			},
			wantErr:   "get_results: error reply: busy",
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
		"connection closed without a reply": {
			wantErr:   "get_results: the connection closed before a complete reply",
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
		"incomplete reply": {
			sock: mockSocket{
				reply: "<boinc_gui_rpc_reply>\n<results>\n",
			},
			wantErr:   "get_results: the connection closed before a complete reply",
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
		"not a BOINC client": {
			sock: mockSocket{
				reply: "SSH-2.0-OpenSSH_10.0\n",
			},
			wantErr:   "get_results: unexpected reply: SSH-2.0-OpenSSH_10.0",
			wantCalls: []string{"connect", "get_results", "disconnect"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			c := newTestCollector(t, &tc.sock, tc.password)
			err := c.Check(t.Context())
			require.EqualError(t, err, tc.wantErr)
			_, public := dyncfg.PublicMessage(err)
			assert.Equal(t, tc.wantPublicErr, public)
			assert.Equal(t, tc.wantCalls, tc.sock.calls)

			tc.sock.calls = nil
			_, err = collecttest.CollectScalarSeries(c)
			require.EqualError(t, err, tc.wantErr)
			assert.Equal(t, tc.wantCalls, tc.sock.calls)
			meta := c.MetricStore().Read().CollectMeta()
			assert.Equal(t, metrix.CollectStatusFailed, meta.LastAttemptStatus)
			assert.Zero(t, meta.LastSuccessSeq)
		})
	}
}

func TestCollector_Reconnect(t *testing.T) {
	sock := &mockSocket{
		remote: true,
		reply:  string(readFile(t, "testdata/get_results.xml")),
	}
	c := newTestCollector(t, sock, mockPassword)
	_, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	before := c.MetricStore().Read().CollectMeta()

	sock.reply = "invalid"
	_, err = collecttest.CollectScalarSeries(c)
	require.ErrorContains(t, err, "get_results")
	assert.Equal(t, before.LastSuccessSeq, c.MetricStore().Read().CollectMeta().LastSuccessSeq)
	_, fresh := c.MetricStore().Read().Value("tasks_total", nil)
	assert.False(t, fresh)

	sock.reply = string(readFile(t, "testdata/get_results_no_tasks.xml"))
	got, err := collecttest.CollectScalarSeries(c)
	require.NoError(t, err)
	assert.Contains(t, got, "tasks_total")
	assert.Zero(t, got["tasks_total"])
	c.Cleanup(t.Context())
	// An authenticated connection is not authenticated again. A new one is.
	assert.Equal(t, []string{
		"connect", "get_results", "auth1", "auth2", "get_results",
		"get_results", "disconnect",
		"connect", "get_results", "auth1", "auth2", "get_results", "disconnect",
	}, sock.calls)
}

func TestCollector_ReplyEndByteAfterLastLine(t *testing.T) {
	reply := readFile(t, "testdata/get_results.xml")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	// The collector reads a reply up to its last line. The 0x03 that ends the reply can arrive after that line, so
	// the server here sends it ahead of the next reply. It accepts one connection only: the collector keeps it.
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		requests := bufio.NewReader(conn)
		var lateEndByte []byte
		for {
			if _, err := requests.ReadString('\x03'); err != nil {
				return
			}
			if _, err := conn.Write(append(lateEndByte, reply...)); err != nil {
				return
			}
			lateEndByte = []byte{'\x03'}
		}
	}()

	c := New()
	c.Address = ln.Addr().String()
	require.NoError(t, c.Init(t.Context()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })

	for range 3 {
		got, err := collecttest.CollectScalarSeries(c)
		require.NoError(t, err)
		assert.Equal(t, 118.0, got["tasks_total"])
	}
}

func TestCollector_Canceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sock := &mockSocket{
		reply:     string(readFile(t, "testdata/get_results_no_tasks.xml")),
		onResults: cancel,
	}
	c := newTestCollector(t, sock, "")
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

func newTestCollector(t *testing.T, sock *mockSocket, password string) *Collector {
	t.Helper()
	c := New()
	c.Password = password
	c.newConn = func(cfg Config, log *logger.Logger) boincConn {
		return &boincClient{
			Logger:   log,
			password: cfg.Password,
			sock:     sock,
		}
	}
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	require.NoError(t, c.Init(t.Context()))
	return c
}

const (
	mockNonce    = "1766300000.123456"
	mockPassword = "synthetic-gui-rpc-pass"
	// The MD5 hash of mockNonce followed by mockPassword.
	mockNonceHash = "2d575384f38c88895b1115caeeefda22"
)

// mockSocket answers like a BOINC client whose GUI RPC password is mockPassword. When remote is set, the client sees
// the connection come from another host and answers get_results with <unauthorized/> until it is authenticated.
type mockSocket struct {
	remote     bool
	reply      string
	connectErr error
	onResults  func()

	authorized bool
	calls      []string
}

func (s *mockSocket) Connect() error {
	s.calls = append(s.calls, "connect")
	s.authorized = false
	return s.connectErr
}

func (s *mockSocket) Disconnect() error {
	s.calls = append(s.calls, "disconnect")
	return nil
}

func (s *mockSocket) Command(command string, process socket.Processor) error {
	const unauthorized = "<boinc_gui_rpc_reply>\n<unauthorized/>\n</boinc_gui_rpc_reply>\n"

	if !strings.HasSuffix(command, "\x03") {
		return errors.New("the request does not end with 0x03")
	}

	var reply string
	switch {
	case strings.Contains(command, "<auth1>"):
		s.calls = append(s.calls, "auth1")
		reply = "<boinc_gui_rpc_reply>\n<nonce>" + mockNonce + "</nonce>\n</boinc_gui_rpc_reply>\n"
	case strings.Contains(command, "<auth2>"):
		s.calls = append(s.calls, "auth2")
		s.authorized = strings.Contains(command, "<nonce_hash>"+mockNonceHash+"</nonce_hash>")
		reply = unauthorized
		if s.authorized {
			reply = "<boinc_gui_rpc_reply>\n<authorized/>\n</boinc_gui_rpc_reply>\n"
		}
	case strings.Contains(command, "<get_results><active_only>0</active_only></get_results>"):
		s.calls = append(s.calls, "get_results")
		if s.onResults != nil {
			s.onResults()
		}
		reply = s.reply
		if s.remote && !s.authorized {
			reply = unauthorized
		}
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
