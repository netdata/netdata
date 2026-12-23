// SPDX-License-Identifier: GPL-3.0-or-later

package collector

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type fixtureHelper struct {
	address   string
	mu        sync.Mutex
	processes []protocol.Process
	requests  []protocol.AttachRequest
	outcome   string
}

// Keep the journal and helper protocol on the real port. Map it to a private
// loopback socket for this test and reuse the same address across restarts.
func (h *fixtureHelper) listen(network, address string) (net.Listener, error) {
	if network != "tcp4" || address != fmt.Sprintf("127.0.0.1:%d", protocol.Port) {
		return nil, fmt.Errorf("unexpected receiver address %s %s", network, address)
	}
	if h.address == "" {
		h.address = "127.0.0.1:0"
	}
	listener, err := net.Listen(network, h.address)
	if err == nil {
		h.address = listener.Addr().String()
	}
	return listener, err
}

func (h *fixtureHelper) discover(context.Context) ([]protocol.Process, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]protocol.Process(nil), h.processes...), nil
}
func (h *fixtureHelper) attach(_ context.Context, req protocol.AttachRequest) protocol.AttachResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.requests = append(h.requests, req)
	return protocol.AttachResult{Status: h.outcome, Detail: "fixture outcome"}
}
func (h *fixtureHelper) count() int { h.mu.Lock(); defer h.mu.Unlock(); return len(h.requests) }

func runtimeFixture(t *testing.T) (RuntimeConfig, *fixtureHelper) {
	t.Helper()
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	require.NoError(t, os.MkdirAll(filepath.Join(proc, "sys/kernel/random"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(proc, "sys/kernel/random/boot_id"), []byte("boot-one\n"), 0600))
	return RuntimeConfig{StateDir: filepath.Join(root, "state"), ProcDir: proc}, &fixtureHelper{
		processes: []protocol.Process{{PID: 42, StartTime: 9876, BootID: "boot-one", UID: 10001, GID: 10001, Application: "checkout", Location: "Host", Eligible: true}}, outcome: protocol.Attached,
	}
}
func fixtureCollector(runtime RuntimeConfig, helper *fixtureHelper) *Collector {
	c := New(runtime)
	c.helper = helper
	c.listen = helper.listen
	c.readPolicy = enabledPolicy
	c.isTerminal = func() bool { return false }
	return c
}

func startFixture(t *testing.T, runtime RuntimeConfig, helper *fixtureHelper) (*Collector, func()) {
	t.Helper()
	c := fixtureCollector(runtime, helper)
	require.NoError(t, c.Init(context.Background()))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	ready := make(chan struct{})
	go func() { done <- c.Run(ctx, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("run failed: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("run not ready")
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("run did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return c, stop
}
func readState(t *testing.T, runtime RuntimeConfig) persistentState {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(runtime.StateDir, "state.json"))
	require.NoError(t, err)
	var s persistentState
	require.NoError(t, json.Unmarshal(b, &s))
	return s
}

func TestRunPersistsReceiverAndDoesNotReattach(t *testing.T) {
	for _, outcome := range []string{protocol.Attached, protocol.Unknown, protocol.Blocked} {
		t.Run(outcome, func(t *testing.T) {
			runtime, h := runtimeFixture(t)
			h.outcome = outcome
			c, stop := startFixture(t, runtime, h)
			require.Eventually(t, func() bool {
				rows := c.Applications()
				return len(rows) == 1 && rows[0].Status != "Attaching" && rows[0].Status != "Queued"
			}, 5*time.Second, 10*time.Millisecond)
			stop()
			before := readState(t, runtime)
			require.Equal(t, 1, h.count())
			require.Len(t, before.Attempts, 1)
			a := before.Attempts[h.processes[0].Instance()]
			require.Len(t, a.Token, 64)
			assert.Equal(t, outcome, a.Status)
			writeProcessStat(t, runtime, a.Process, "S")
			candidate := New(runtime)
			require.NoError(t, candidate.Init(context.Background()))
			require.Equal(t, before, readState(t, runtime), "Init must not mutate or load active ownership")
			second, stopSecond := startFixture(t, runtime, h)
			require.Eventually(t, func() bool {
				rows := second.Applications()
				return len(rows) == 1 && rows[0].Status != "Unverified"
			}, 5*time.Second, 10*time.Millisecond)
			assert.Equal(t, 1, h.count(), "process identity must never be reinjected after restart")
			assert.Equal(t, before, readState(t, runtime))
			second.mu.Lock()
			_, admitted := second.credentials[sha256.Sum256([]byte(a.Token))]
			second.mu.Unlock()
			assert.Equal(t, outcome != protocol.Blocked, admitted, "only acknowledged or uncertain attempts may export")
			stopSecond()
		})
	}
}

func TestRunLockAndPortOwnership(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c, stop := startFixture(t, runtime, h)
	require.Eventually(t, func() bool { return len(c.Applications()) == 1 }, 5*time.Second, 10*time.Millisecond)
	other := fixtureCollector(runtime, h)
	require.ErrorContains(t, other.Run(context.Background(), func() {}), "another java.plugin")
	stop()
	listener, err := net.Listen("tcp4", h.address)
	require.NoError(t, err)
	defer listener.Close()
	require.ErrorContains(t, other.Run(context.Background(), func() {}), "bind persisted")
	assert.Equal(t, 1, h.count())
}

func TestRunRefusesDamagedStateAndInteractiveMutation(t *testing.T) {
	runtime, h := runtimeFixture(t)
	require.NoError(t, os.MkdirAll(runtime.StateDir, 0700))
	path := filepath.Join(runtime.StateDir, "state.json")
	require.NoError(t, os.WriteFile(path, []byte("{damaged"), 0600))
	c := fixtureCollector(runtime, h)
	require.ErrorContains(t, c.Run(context.Background(), func() {}), "attachment state")
	c.isTerminal = func() bool { return true }
	require.ErrorContains(t, c.Run(context.Background(), func() {}), "interactive")
	b, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "{damaged", string(b))
	assert.Zero(t, h.count())
}

func enabledPolicy() (consent.Policy, error) { return consent.Policy{Enabled: true}, nil }

func TestMissingScanAndRetirement(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.readPolicy = enabledPolicy
	j, err := openJournal(runtime.StateDir, "boot-one")
	require.NoError(t, err)
	defer j.close()
	p := h.processes[0]
	pending, err := c.reconcile(j, h.processes, consent.Policy{Enabled: true}, "")
	require.NoError(t, err)
	req, err := c.dispatch(t.Context(), j, pending)
	require.NoError(t, err)
	require.NotNil(t, req)
	require.NoError(t, c.acknowledge(j, p.Instance(), protocol.AttachResult{Status: protocol.Attached}))
	dir := filepath.Join(runtime.ProcDir, "42")
	require.NoError(t, os.MkdirAll(dir, 0700))
	for _, tc := range []struct {
		stat   string
		retire bool
	}{
		{"unreadable stat", false}, {"42 (java) S " + strings.Repeat("0 ", 18) + "9876", false},
		{"42 (java) Z " + strings.Repeat("0 ", 18) + "9876", true},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "stat"), []byte(tc.stat), 0600))
		_, err = c.reconcile(j, nil, consent.Policy{Enabled: true}, "")
		require.NoError(t, err)
		assert.Equal(t, tc.retire, len(c.credentials) == 0)
		assert.Equal(t, tc.retire, len(j.state.Attempts) == 0)
		assert.Equal(t, tc.retire, len(c.Applications()) == 0)
	}
}

func TestReceiverAuthenticatesBeforeDecodeAndBindsIdentity(t *testing.T) {
	c := New(RuntimeConfig{})
	c.readPolicy = enabledPolicy
	a := attempt{Process: protocol.Process{PID: 42, StartTime: 1, BootID: "test", Application: "fixture-service"}, Token: strings.Repeat("a", 64)}
	c.admit(a)
	send := func(token string, data []byte) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/x-protobuf")
		r.Header.Set("x-netdata-java-token", token)
		w := httptest.NewRecorder()
		c.receiver()(w, r)
		return w.Code
	}
	assert.Equal(t, http.StatusUnauthorized, send("", []byte("bad protobuf")))
	assert.Equal(t, http.StatusUnauthorized, send(strings.Repeat("b", 64), []byte("bad protobuf")))
	data, err := os.ReadFile("../ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	var req collectorv1.ExportMetricsServiceRequest
	require.NoError(t, protojson.Unmarshal(data, &req))
	wire, err := proto.Marshal(&req)
	require.NoError(t, err)
	assert.Equal(t, http.StatusForbidden, send(a.Token, wire), "another process identity cannot be forged by an admitted application")
	c.revoke(a.Process.Instance())
	assert.Equal(t, http.StatusUnauthorized, send(a.Token, wire))
}
