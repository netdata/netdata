// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"errors"
	"fmt"
	"io"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/pkg/funcapi"
	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dnshistory"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
)

func TestHistoryFunctionUntouchedStatusHasNoWindow(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	t.Cleanup(stop)

	// DynCfg Test runs the validation lifecycle without starting acquisition.
	probe := New(store)
	probe.QueryHistory = &HistoryConfig{Enabled: true}
	require.NoError(t, probe.Init(t.Context()))
	require.NoError(t, probe.Check(t.Context()))
	probe.Cleanup(t.Context())

	now := time.Now().Add(time.Hour).UnixMicro()
	result, status := startupHistory(t, store, now, now+10)
	require.EqualValues(t, 503, status)
	require.Equal(t, dnshistory.StateDisabled, result.State)
	require.Empty(t, result.Intervals)
}

func TestRequestedHistoryAcrossCaptureStartupAndRetry(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	t.Cleanup(stop)

	first := New(store)
	first.QueryHistory = &HistoryConfig{Enabled: true}
	firstRun := jobruntime.NewManagedRun(t.Context(), nil)
	entered, fail := make(chan int64, 1), make(chan struct{})
	first.openReader = func() (packetReader, error) {
		entered <- time.Now().UnixMicro()
		select {
		case <-fail:
			return nil, syscall.EWOULDBLOCK
		case <-firstRun.Context().Done():
			return nil, firstRun.Context().Err()
		}
	}
	firstJob := startHistoryJob(t, first, firstRun)
	attempt := ebpftest.Receive(t, entered)
	starting, _ := startupHistory(t, store, attempt, time.Now().UnixMicro())
	require.Equal(t, dnshistory.StateUnknown, starting.State)
	require.False(t, starting.Recording)
	close(fail)
	ebpftest.Receive(t, firstRun.StartupDone())
	require.ErrorIs(t, firstRun.StartupErr(), syscall.EWOULDBLOCK)
	require.True(t, firstRun.Failure().Retryable())
	firstJob.Stop()

	retryGap := time.Now().UnixMicro()
	retrying := store.Coverage(t.Context(), attempt, retryGap)
	require.Equal(t, dnshistory.StateUnknown, retrying.State)
	require.False(t, retrying.Recording)

	second := New(store)
	second.QueryHistory = &HistoryConfig{Enabled: true}
	secondRun := jobruntime.NewManagedRun(t.Context(), nil)
	attaching, allowAttach := make(chan int64, 1), make(chan struct{})
	reader := &historyCheckpointReader{
		ctx: secondRun.Context(), sampled: make(chan int64, 2),
		beforeAttach: func() {
			attaching <- time.Now().UnixMicro()
			select {
			case <-allowAttach:
			case <-secondRun.Context().Done():
			}
		},
	}
	writer := &testWriter{snapshots: make(chan []native.Flow, 3)}
	second.openReader = func() (packetReader, error) { return reader, nil }
	second.openWriter = func(int) (publisher, error) { return writer, nil }
	secondJob := startHistoryJob(t, second, secondRun)
	attachStart := ebpftest.Receive(t, attaching)
	pendingAttach := store.Coverage(t.Context(), attachStart, time.Now().UnixMicro())
	require.Equal(t, dnshistory.StateUnknown, pendingAttach.State)
	require.False(t, pendingAttach.Recording)
	close(allowAttach)
	ebpftest.Receive(t, secondRun.StartupDone())
	require.NoError(t, secondRun.StartupErr())
	var sample int64
	require.Eventually(t, func() bool {
		select {
		case sample = <-reader.sampled:
			return true
		default:
			secondJob.Tick(second.UpdateEvery)
			return false
		}
	}, 3*time.Second, time.Millisecond)

	result, status := startupHistory(t, store, attempt, retryGap-1)
	require.EqualValues(t, 200, status)
	require.Equal(t, dnshistory.StateUnknown, result.State)
	for _, interval := range result.Intervals {
		require.Equal(t, dnshistory.StateUnknown, interval.State)
	}
	gap := store.Coverage(t.Context(), attempt, reader.attachedAt)
	require.Equal(t, dnshistory.StateUnknown, gap.State)
	healthy := store.Coverage(t.Context(), sample-1, sample)
	require.Equal(t, dnshistory.StateVerified, healthy.State)
	require.True(t, healthy.Recording)

	secondJob.Stop()
	future := time.Now().Add(time.Hour).UnixMicro()
	result, status = startupHistory(t, store, future, future+10)
	require.EqualValues(t, 200, status)
	require.Equal(t, dnshistory.StateUnknown, result.State)
	require.Equal(t, []dnshistory.Interval{{
		AfterUsec: future, BeforeUsec: future + 11,
		State: dnshistory.StateUnknown, Reason: dnshistory.ReasonNoCheckpoint,
	}}, result.Intervals)
}

func TestHistoryStartupStopAndTimeoutCoverage(t *testing.T) {
	requestedStop := errors.New("retire pending job")
	for _, test := range []struct {
		name      string
		interrupt func(*jobruntime.ManagedRun)
		after     string
		reason    string
	}{
		{
			name:      "requested stop",
			interrupt: func(run *jobruntime.ManagedRun) { run.Stop(requestedStop) },
			after:     dnshistory.StateDisabled,
			reason:    dnshistory.ReasonDisabled,
		},
		{
			name:      "retryable timeout",
			interrupt: (*jobruntime.ManagedRun).Timeout,
			after:     dnshistory.StateUnknown,
			reason:    dnshistory.ReasonNoCheckpoint,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			historyTestEnvironment(t)
			store, stop := startHistoryStore(t)
			t.Cleanup(stop)

			collector := New(store)
			collector.QueryHistory = &HistoryConfig{Enabled: true}
			run := jobruntime.NewManagedRun(t.Context(), nil)
			entered := make(chan int64, 1)
			collector.openReader = func() (packetReader, error) {
				entered <- time.Now().UnixMicro()
				<-run.Context().Done()
				return nil, run.Context().Err()
			}
			job := startHistoryJob(t, collector, run)
			attempt := ebpftest.Receive(t, entered)
			during := time.Now().UnixMicro()
			pending := store.Coverage(t.Context(), attempt, during)
			require.Equal(t, dnshistory.StateUnknown, pending.State)
			require.False(t, pending.Recording)

			test.interrupt(run)
			ebpftest.Receive(t, run.StartupDone())
			if test.after == dnshistory.StateDisabled {
				require.ErrorIs(t, run.StartupErr(), requestedStop)
				require.Nil(t, run.Failure())
			} else {
				require.Error(t, run.StartupErr())
				require.True(t, run.Failure().Retryable())
			}
			job.Stop()

			after := time.Now().UnixMicro()
			past := store.Coverage(t.Context(), attempt, during)
			require.Equal(t, dnshistory.StateUnknown, past.State)
			require.False(t, past.Recording)

			following := store.Coverage(t.Context(), after, time.Now().UnixMicro())
			require.Equal(t, test.after, following.State)
			require.Equal(t, test.reason, following.Reason)
			require.False(t, following.Recording)
		})
	}
}

func TestHistoryTimeoutAfterCaptureAttachment(t *testing.T) {
	historyTestEnvironment(t)
	store, stop := startHistoryStore(t)
	t.Cleanup(stop)
	run := jobruntime.NewManagedRun(t.Context(), nil)
	collector := New(store)
	collector.QueryHistory = &HistoryConfig{Enabled: true}
	require.NoError(t, collector.Init(run.Context()))
	t.Cleanup(func() { collector.Cleanup(t.Context()) })
	reader := &historyCheckpointReader{ctx: run.Context(), beforeAttach: func() {}}
	collector.openReader = func() (packetReader, error) { return reader, nil }
	collector.openWriter = func(int) (publisher, error) {
		return &testWriter{snapshots: make(chan []native.Flow, 1)}, nil
	}

	err := collector.Run(run.Context(), func() {
		require.NotNil(t, reader.checkpoint)
		run.Timeout()
		run.Ready()
	})
	require.ErrorIs(t, err, context.Canceled)
	require.True(t, run.Failure().Retryable())
	require.Nil(t, reader.checkpoint)
	after := time.Now().UnixMicro()
	require.Eventually(t, func() bool { return time.Now().UnixMicro() > after }, time.Second, time.Microsecond)
	result := store.Coverage(t.Context(), after, time.Now().UnixMicro())
	require.False(t, result.Recording)
	require.Equal(t, dnshistory.StateUnknown, result.State)
	require.Equal(t, dnshistory.ReasonNoCheckpoint, result.Reason)
}

func startupHistory(t *testing.T, store *dnshistory.Store, after, before int64) (dnshistory.Coverage, any) {
	t.Helper()
	handler := HistoryProvider(store).NewHandler().(funcapi.RawMethodHandler)
	response := handler.HandleRaw(t.Context(), funcapi.RawMethodRequest{
		Method: historyMethod, Permissions: "0x0013", Timeout: 3 * time.Second,
		Payload: []byte(fmt.Sprintf(`{"after":%d,"before":%d}`, after, before)),
	})
	result, ok := response.RawResponse["dns_coverage"].(dnshistory.Coverage)
	require.True(t, ok, "%+v", response)
	return result, response.RawResponse["status"]
}

func startHistoryJob(t *testing.T, collector *Collector, run *jobruntime.ManagedRun) *jobruntime.JobV2 {
	t.Helper()
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName: "ebpf-dev", Name: "dns", ModuleName: "dns", FullName: "dns",
		Module: collector, Out: io.Discard, IsStock: true,
		UpdateEvery: collector.UpdateEvery, AutoDetectEvery: 5,
	})
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.StartManaged(run)
	}()
	t.Cleanup(func() {
		run.Stop(nil)
		ebpftest.Receive(t, done)
		job.Cleanup()
	})
	return job
}

type historyCheckpointReader struct {
	ctx          context.Context
	checkpoint   func(native.HistoryCheckpoint)
	sampled      chan int64
	attachedAt   int64
	beforeAttach func()
}

func (r *historyCheckpointReader) SetHistorySink(_ func(native.Event), checkpoint func(native.HistoryCheckpoint)) {
	if checkpoint != nil {
		r.beforeAttach()
		r.attachedAt = time.Now().UnixMicro()
	}
	r.checkpoint = checkpoint
}
func (r *historyCheckpointReader) Pump() error {
	<-r.ctx.Done()
	return nil
}
func (r *historyCheckpointReader) Snapshot() (native.Snapshot, error) {
	at := time.Now().UnixMicro()
	r.checkpoint(native.HistoryCheckpoint{AtUsec: at, VerifiedThroughUsec: at})
	r.sampled <- at
	return native.Snapshot{}, nil
}
func (*historyCheckpointReader) Close() {}
