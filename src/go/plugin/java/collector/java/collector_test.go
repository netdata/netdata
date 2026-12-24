// SPDX-License-Identifier: GPL-3.0-or-later

package java

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/netdata/netdata/go/plugins/pkg/metrix"
	"github.com/netdata/netdata/go/plugins/plugin/framework/chartengine"
	"github.com/netdata/netdata/go/plugins/plugin/java/consent"
	"github.com/netdata/netdata/go/plugins/plugin/java/protocol"
	"github.com/stretchr/testify/require"
	collectorv1 "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func TestExportThroughReceiverAndCharts(t *testing.T) {
	c := New(RuntimeConfig{})
	c.readPolicy = enabledPolicy
	c.ingress.Admit("fixture-instance", "fixture-service")
	c.targets["fixture-instance"] = targetState{Process: protocol.Process{Application: "fixture-service", PID: 12, UID: 1001}, Status: protocol.Attached}
	token := strings.Repeat("a", 64)
	c.credentials[sha256.Sum256([]byte(token))] = admission{instance: "fixture-instance", application: "fixture-service", uid: 1001}
	data, err := os.ReadFile("internal/ingest/testdata/java-2.34.0.json")
	require.NoError(t, err)
	var req collectorv1.ExportMetricsServiceRequest
	require.NoError(t, protojson.Unmarshal(data, &req))
	now := time.Unix(1791540100, 0)
	c.now = func() time.Time { return now }
	send := func() {
		data, err := proto.Marshal(&req)
		require.NoError(t, err)
		r := httptest.NewRequest(http.MethodPost, "/v1/metrics", bytes.NewReader(data))
		r.Header.Set("Content-Type", "application/x-protobuf")
		r.Header.Set("x-netdata-java-token", token)
		w := httptest.NewRecorder()
		c.receiver()(w, r)
		require.Equal(t, 200, w.Code)
		var response collectorv1.ExportMetricsServiceResponse
		require.NoError(t, proto.Unmarshal(w.Body.Bytes(), &response))
		require.Nil(t, response.PartialSuccess)
	}
	managed, ok := metrix.AsCycleManagedStore(c.store)
	require.True(t, ok)
	cycle := managed.CycleController()
	engine, err := chartengine.New()
	require.NoError(t, err)
	require.NoError(t, engine.LoadYAML([]byte(charts), 1))
	collect := func() map[string]bool {
		cycle.BeginCycle()
		require.NoError(t, c.Collect(t.Context()))
		require.NoError(t, cycle.CommitCycleSuccess())
		plan, err := engine.PreparePlan(c.store.Read(metrix.ReadRaw(), metrix.ReadFlatten()))
		require.NoError(t, err)
		defer func() { require.NoError(t, plan.Commit()) }()
		created := make(map[string]bool)
		for _, a := range plan.Plan().Actions {
			if action, ok := a.(chartengine.CreateChartAction); ok {
				require.Equal(t, "fixture-instance", action.Labels["instance"])
				created[action.Meta.Context] = true
			}
		}
		return created
	}
	send()
	require.Equal(t, "Collecting", c.Applications()[0].Status)
	require.Len(t, collect(), 3, "pool gauges available before first HTTP interval")
	now = now.Add(time.Second)
	for _, s := range req.ResourceMetrics[0].ScopeMetrics {
		for _, m := range s.Metrics {
			for _, p := range m.GetGauge().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
			}
			for _, p := range m.GetHistogram().GetDataPoints() {
				p.TimeUnixNano = uint64(now.UnixNano())
				p.Count++
				p.BucketCounts[0]++
				*p.Sum += 0.003
			}
		}
	}
	send()
	require.Len(t, collect(), 4)
	now = now.Add(6 * time.Second)
	require.Equal(t, "No fresh data", c.Applications()[0].Status)
}

type waitingHelper struct {
	*fixtureHelper
	scans   atomic.Int32
	started chan struct{}
	stopped chan struct{}
}

func (h *waitingHelper) discover(ctx context.Context) ([]protocol.Process, error) {
	if h.scans.Add(1) == 2 {
		return nil, errors.New("temporary discovery failure")
	}
	return h.fixtureHelper.discover(ctx)
}
func (h *waitingHelper) attach(ctx context.Context, req protocol.AttachRequest) protocol.AttachResult {
	close(h.started)
	<-ctx.Done()
	close(h.stopped)
	return protocol.AttachResult{Status: protocol.Unknown}
}

func TestDiscoveryRunsImmediatelyThenEveryMinute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &waitingHelper{fixtureHelper: &fixtureHelper{}}
		c := New(RuntimeConfig{})
		c.helper = h
		c.readPolicy = enabledPolicy
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- c.monitor(ctx, &journal{}, nil) }()

		synctest.Wait()
		require.EqualValues(t, 1, h.scans.Load())
		// The second scan fails. A failed discovery uses the same delay.
		for scan := 2; scan <= 3; scan++ {
			time.Sleep(59 * time.Second)
			synctest.Wait()
			require.EqualValues(t, scan-1, h.scans.Load())
			time.Sleep(time.Second)
			synctest.Wait()
			require.EqualValues(t, scan, h.scans.Load())
		}
		cancel()
		require.NoError(t, <-done)
	})
}

func TestWithdrawalWhileAttaching(t *testing.T) {
	runtime, h := runtimeFixture(t)
	helper := &waitingHelper{fixtureHelper: h, started: make(chan struct{}), stopped: make(chan struct{})}
	c := fixtureCollector(runtime, h)
	c.helper = helper
	c.scanInterval = 20 * time.Millisecond
	var withdrawn atomic.Bool
	c.readPolicy = func() (consent.Policy, error) { return consent.Policy{Enabled: !withdrawn.Load()}, nil }
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	go func() { done <- c.Run(ctx, func() {}) }()
	select {
	case <-helper.started:
	case <-ctx.Done():
		t.Fatal("helper did not start")
	}
	require.Eventually(t, func() bool { return helper.scans.Load() >= 3 }, time.Second, 10*time.Millisecond)
	before := readState(t, runtime)
	require.Equal(t, protocol.Unknown, before.Attempts[h.processes[0].Instance()].Status)
	withdrawn.Store(true)
	select {
	case err := <-done:
		require.ErrorIs(t, err, ErrDisabled)
	case <-ctx.Done():
		t.Fatal("withdrawal blocked")
	}
	require.Empty(t, c.credentials)
	require.Empty(t, c.Applications())
	select {
	case <-helper.stopped:
	default:
		t.Fatal("worker survived owner")
	}
	require.Equal(t, before, readState(t, runtime))
}

func TestDefaultOffNeverRunsHelper(t *testing.T) {
	runtime, h := runtimeFixture(t)
	c := New(runtime)
	c.helper = h
	c.isTerminal = func() bool { return false }
	for _, err := range []error{nil, errors.New("invalid policy")} {
		c.readPolicy = func() (consent.Policy, error) { return consent.Policy{}, err }
		require.Error(t, c.Check(t.Context()))
		require.Error(t, c.Run(t.Context(), func() { t.Fatal("ready without grant") }))
		require.NoDirExists(t, runtime.StateDir)
		require.Zero(t, h.count())
	}
}
