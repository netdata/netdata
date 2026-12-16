// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !windows

package intelgpu

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/agent/jobmgr/lifecycle"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/streamexec/streamexectest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain doubles as the fake intel_gpu_top; see streamexectest.
func TestMain(m *testing.M) {
	streamexectest.RunIfFake()
	os.Exit(m.Run())
}

// newProcessCollector returns an initialized collector whose ndsudo starts the test binary as intel_gpu_top.
// go.d.plugin cannot signal it, as with the root intel_gpu_top that ndsudo runs.
func newProcessCollector(t *testing.T, updateEvery int, device string) (*Collector, *streamexectest.Fake) {
	t.Helper()
	fake := streamexectest.NewFake(t)
	t.Cleanup(ndexec.DenyNDSudoSignalsForTests())
	c := New()
	c.UpdateEvery = updateEvery
	c.Device = device
	require.NoError(t, c.Init(context.Background()))
	t.Cleanup(func() { c.Cleanup(context.Background()) })
	return c, fake
}

// goCheck runs Check in the background, since it waits for the first sample.
func goCheck(c *Collector) <-chan error {
	done := make(chan error, 1)
	go func() { done <- c.Check(context.Background()) }()
	return done
}

func waitCheck(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("Check did not return")
		return nil
	}
}

// sendFirstSamples makes the fake print the sample of its start, which covers almost no time, and then a complete one.
func sendFirstSamples(t *testing.T, conn *streamexectest.Conn) {
	t.Helper()
	sendSample(t, conn, []byte(`{
	"frequency": {"actual": 999999},
	"engines": {"Startup": {"busy": 100}}
}`))
	sendSample(t, conn, dataSampleJSON)
}

// sendSample makes the fake print a sample as intel_gpu_top does once the next one starts: its object, with "," after
// the closing brace.
func sendSample(t *testing.T, conn *streamexectest.Conn, data []byte) {
	t.Helper()
	conn.Raw(t, strings.TrimRight(string(data), "\n")+",\n")
}

func TestGPUTopProcess_Arguments(t *testing.T) {
	for name, tc := range map[string]struct {
		updateEvery int
		device      string
		wantArgs    []string
	}{
		"every second":      {updateEvery: 1, wantArgs: []string{"igt-json", "--interval", "900"}},
		"every two seconds": {updateEvery: 2, wantArgs: []string{"igt-json", "--interval", "1500"}},
		"slower collection": {updateEvery: 10, wantArgs: []string{"igt-json", "--interval", "2500"}},
		"selected GPU":      {updateEvery: 1, device: "drm:/dev/dri/card0", wantArgs: []string{"igt-device-json", "--interval", "900", "--device", "drm:/dev/dri/card0"}},
	} {
		t.Run(name, func(t *testing.T) {
			c, fake := newProcessCollector(t, tc.updateEvery, tc.device)
			done := goCheck(c)
			conn := fake.Accept(t)
			assert.Equal(t, tc.wantArgs, conn.Args)
			conn.Exit(t, 0)
			require.Error(t, waitCheck(t, done))
		})
	}
}

func TestGPUTopProcess_Collects(t *testing.T) {
	// The first sample may take the stall timeout (8.5s at this interval), which leaves room for a slow fake start.
	c, fake := newProcessCollector(t, 3, "")
	done := goCheck(c)
	conn := fake.Accept(t)
	conn.Raw(t, "[\n\n") // intel_gpu_top opens its JSON array before the first sample
	sendFirstSamples(t, conn)
	require.NoError(t, waitCheck(t, done))
	assertSampleReadings(t, c)

	// intel_gpu_top keeps writing, so its next write after Cleanup closes its output ends it.
	conn.Noise(t, "noise")
	began := time.Now()
	c.Cleanup(context.Background())
	assert.Less(t, time.Since(began), 2*time.Second, "Cleanup waited for a writing intel_gpu_top")
	conn.RequireExited(t)
}

func TestGPUTopProcess_CheckFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare func(*testing.T)
		act     func(*testing.T, *streamexectest.Fake)
		wantErr string
	}{
		"intel_gpu_top not installed": {
			// ndsudo exits with 4 when it does not find the command.
			act:     func(t *testing.T, fake *streamexectest.Fake) { fake.Accept(t).Exit(t, 4) },
			wantErr: "intel_gpu_top exited: exit status 4",
		},
		"ndsudo not installed": {
			prepare: func(t *testing.T) {
				t.Cleanup(ndexec.SetRunnerPathsForTests("", filepath.Join(t.TempDir(), "missing-ndsudo")))
			},
			act:     func(*testing.T, *streamexectest.Fake) {},
			wantErr: "start intel_gpu_top",
		},
	} {
		t.Run(name, func(t *testing.T) {
			// The stall timeout at this interval (8.5s) leaves room for a slow fake start before the failure.
			c, fake := newProcessCollector(t, 3, "")
			if tc.prepare != nil {
				tc.prepare(t)
			}
			timing := sampleTiming(samplingInterval(3))
			done := goCheck(c)
			tc.act(t, fake)
			began := time.Now()

			require.ErrorContains(t, waitCheck(t, done), tc.wantErr)
			assert.Less(t, time.Since(began), timing.StallTimeout, "a failure waited for the stall timeout")
			fake.RequireNoStart(t, timing.RestartDelayMin+500*time.Millisecond) // no restart after a failed Check
		})
	}
}

func TestGPUTopProcess_RestartsWithoutSamples(t *testing.T) {
	// A sample stays current for two sampling intervals (3s); intel_gpu_top is replaced after 5.5s without one.
	c, fake := newProcessCollector(t, 2, "")
	done := goCheck(c)
	conn := fake.Accept(t)
	sendFirstSamples(t, conn)
	require.NoError(t, waitCheck(t, done))
	assertSampleReadings(t, c)

	// intel_gpu_top keeps running and writing, but completes no sample: the sample ages out before the stall timeout
	// withdraws it, and intel_gpu_top is replaced.
	conn.Noise(t, "noise")
	stallTimeout := sampleTiming(samplingInterval(2)).StallTimeout
	began := time.Now()
	require.Eventually(t, func() bool { return collectOnce(c) != nil }, stallTimeout, 20*time.Millisecond)
	assert.Less(t, time.Since(began), stallTimeout-500*time.Millisecond, "the sample did not age out before the stall")
	replacement := fake.Accept(t)
	conn.RequireExited(t)

	sendFirstSamples(t, replacement)
	require.Eventually(t, func() bool { return collectOnce(c) == nil }, 3*time.Second, 20*time.Millisecond)
	assertSampleReadings(t, c)
}

func TestGPUTopProcess_CleanupIsBounded(t *testing.T) {
	c, fake := newProcessCollector(t, 2, "")
	done := goCheck(c)
	conn := fake.Accept(t)
	sendFirstSamples(t, conn)
	require.NoError(t, waitCheck(t, done))

	// An intel_gpu_top that stops writing cannot be ended: Cleanup waits for it at most the stall timeout.
	stallTimeout := sampleTiming(samplingInterval(2)).StallTimeout
	began := time.Now()
	c.Cleanup(context.Background())
	elapsed := time.Since(began)
	assert.GreaterOrEqual(t, elapsed, stallTimeout)
	assert.Less(t, elapsed, stallTimeout+2*time.Second)

	conn.RequireRunning(t)
	conn.Line(t, "late") // its next write ends it
	conn.WaitExited(t)
}

func TestSamplingInterval(t *testing.T) {
	for updateEvery := 1; updateEvery <= 300; updateEvery++ {
		interval := samplingInterval(updateEvery)
		timing := sampleTiming(interval)

		// Every collection finds a new sample.
		require.Less(t, interval, time.Duration(updateEvery)*time.Second, "update_every %d", updateEvery)
		// A sample arrives every interval; one missed sample is neither a gap nor a stall.
		require.Greater(t, timing.MaxSampleAge, interval, "update_every %d", updateEvery)
		require.Greater(t, timing.StallTimeout, timing.MaxSampleAge, "update_every %d", updateEvery)
		// The first sample takes two intervals and the time intel_gpu_top needs to start.
		require.Greater(t, timing.StallTimeout, 2*interval+time.Second, "update_every %d", updateEvery)
		// Cleanup waits up to the stall timeout for an intel_gpu_top that cannot be signaled.
		require.Less(t, timing.StallTimeout, lifecycle.DefaultShutdownTimeout, "update_every %d", updateEvery)
	}
}

func assertSampleReadings(t *testing.T, c *Collector) {
	t.Helper()
	got, err := collectReadings(c)
	require.NoError(t, err)
	assert.Equal(t, sampleReadings, got)
}

func collectOnce(c *Collector) error {
	_, err := collectReadings(c)
	return err
}
