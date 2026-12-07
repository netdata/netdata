// SPDX-License-Identifier: GPL-3.0-or-later

package dns

import (
	"context"
	"errors"
	"io"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v2"

	native "github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/dns"
	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/ebpftest"
	"github.com/netdata/netdata/go/plugins/plugin/framework/collectorapi"
	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/collecttest"
)

func TestConfiguration(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg)
	creator, ok := reg.Lookup("dns")
	require.True(t, ok)
	require.True(t, creator.Disabled)
	require.Equal(t, collectorapi.InstancePolicySingle, creator.InstancePolicy)
	require.Equal(t, 10, creator.UpdateEvery)
	c := creator.CreateV2().(*Collector)
	collecttest.TestConfigurationSerialize(t, c, []byte(`{"update_every":10}`), []byte("update_every: 10\n"))
	require.ErrorContains(t, yaml.Unmarshal([]byte("enabled: false\nvnode: remote\n"), c), "local host")
	for _, seconds := range []int{1, 10, 20} {
		c.UpdateEvery = seconds
		require.NoError(t, c.Init(t.Context()))
	}
	for _, seconds := range []int{-1, 0, 21} {
		c.UpdateEvery = seconds
		require.ErrorContains(t, c.Init(t.Context()), "between 1 and 20")
	}
}

func TestStockDNSWriterContentionIsRetryable(t *testing.T) {
	reg := collectorapi.Registry{}
	Register(reg)
	creator, ok := reg.Lookup("dns")
	require.True(t, ok)
	c := creator.CreateV2().(*Collector)
	c.openReader = func() (packetReader, error) { return &testReader{}, nil }
	c.openWriter = func(int) (publisher, error) { return nil, syscall.EWOULDBLOCK }
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName: "ebpf-dev", Name: "dns", ModuleName: "dns", FullName: "dns",
		Module: c, Out: io.Discard, IsStock: true,
		UpdateEvery: creator.UpdateEvery, AutoDetectEvery: creator.AutoDetectionRetry,
	})
	t.Cleanup(job.Cleanup)
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	run := jobruntime.NewManagedRun(t.Context(), nil)
	job.StartManaged(run)

	require.ErrorIs(t, run.StartupErr(), syscall.EWOULDBLOCK)
	require.True(t, run.Failure().Retryable())
	require.Equal(t, 5, job.AutoDetectionEvery())
}

func TestManagedDNSPublication(t *testing.T) {
	synctest.Test(t, testManagedDNSPublication)
}

func testManagedDNSPublication(t *testing.T) {
	run := jobruntime.NewManagedRun(t.Context(), nil)
	rows := []native.Flow{{Domain: "example.test", QueryType: 1, Protocol: 17, IPVersion: 4}}
	reader := &testReader{ctx: run.Context(), rows: rows, failures: make(chan error, 1)}
	writer := &testWriter{snapshots: make(chan []native.Flow, 2)}
	c := New()
	var opens, interval int
	c.openReader = func() (packetReader, error) { opens++; return reader, nil }
	c.openWriter = func(n int) (publisher, error) { interval = n; return writer, nil }
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName: "ebpf-dev", Name: "dns", ModuleName: "dns", FullName: "dns",
		Module: c, Out: io.Discard, UpdateEvery: c.UpdateEvery,
	})
	require.NoError(t, job.AutoDetectionManaged(t.Context()))
	require.Zero(t, opens)
	done := make(chan struct{})
	go func() {
		defer close(done)
		job.StartManaged(run)
	}()
	t.Cleanup(func() {
		run.Stop(nil)
		ebpftest.Receive(t, done)
		job.Cleanup()
		require.Equal(t, 1, reader.closes)
		require.Equal(t, 1, writer.closes)
	})
	ebpftest.Receive(t, run.StartupDone())
	require.NoError(t, run.StartupErr())
	require.Equal(t, 10, interval)
	require.Empty(t, ebpftest.Receive(t, writer.snapshots))
	// Tick is nonblocking. Wait until StartManaged is listening for it.
	synctest.Wait()
	job.Tick(10)
	require.Equal(t, rows, ebpftest.Receive(t, writer.snapshots))
	reader.failures <- errors.New("packet interface closed")
	ebpftest.Receive(t, done)
	require.ErrorContains(t, run.Failure(), "packet interface closed")
}

func TestInitialPublishFailure(t *testing.T) {
	c := New()
	reader := &testReader{}
	writer := &testWriter{err: errors.New("semaphore unavailable")}
	c.openReader = func() (packetReader, error) { return reader, nil }
	c.openWriter = func(int) (publisher, error) { return writer, nil }
	err := c.Run(t.Context(), func() { t.Fatal("job announced readiness after a failed initial publication") })
	require.ErrorContains(t, err, "semaphore unavailable")
	c.Cleanup(t.Context())
	c.Cleanup(t.Context())
	require.Equal(t, 1, reader.closes)
	require.Equal(t, 1, writer.closes)
}

type testReader struct {
	ctx      context.Context
	rows     []native.Flow
	failures chan error
	closes   int
}

func (r *testReader) Pump() error {
	select {
	case err := <-r.failures:
		return err
	case <-r.ctx.Done():
		return nil
	}
}
func (r *testReader) Snapshot() ([]native.Flow, error) { return r.rows, nil }
func (r *testReader) Close()                           { r.closes++ }

type testWriter struct {
	snapshots chan []native.Flow
	err       error
	closes    int
}

func (w *testWriter) Publish(rows []native.Flow) error {
	if w.err == nil {
		w.snapshots <- rows
	}
	return w.err
}
func (w *testWriter) Close() { w.closes++ }
