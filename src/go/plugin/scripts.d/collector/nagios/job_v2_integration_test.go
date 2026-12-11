// SPDX-License-Identifier: GPL-3.0-or-later

package nagios

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/framework/jobruntime"
	"github.com/netdata/netdata/go/plugins/plugin/scripts.d/collector/nagios/internal/output"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNagiosCollectorJobV2(t *testing.T) {
	truePluginPath := writeTestPluginFile(t, "true")

	type jobCaseState struct {
		job         *jobruntime.JobV2
		out         *lockedBuffer
		startedFile string
	}

	tests := map[string]struct {
		setup func(*testing.T) jobCaseState
		run   func(*testing.T, jobCaseState)
	}{
		"emits perfdata-derived metrics on tick": {
			setup: func(t *testing.T) jobCaseState {
				t.Helper()
				now := time.Date(2026, 3, 21, 12, 0, 0, 0, time.UTC)
				runner := &fakeRunner{
					results: []fakeRun{
						{
							result: checkRunResult{
								ServiceState: "OK",
								JobState:     "OK",
								Parsed: output.ParsedOutput{
									Perfdata: []output.PerfDatum{
										{Label: "requests", Unit: "c", Value: 7},
									},
								},
							},
						},
					},
				}
				coll := newTestCollector()
				coll.runner = runner
				coll.now = func() time.Time { return now }
				coll.Config.JobConfig = JobConfig{
					Name:          "jobv2",
					Plugin:        truePluginPath,
					CheckInterval: confDuration(5 * time.Minute),
					RetryInterval: confDuration(1 * time.Minute),
				}
				coll.Config.UpdateEvery = 1

				out := &lockedBuffer{}
				job := newTestJobV2(t, "jobv2", coll, out)
				return jobCaseState{job: job, out: out}
			},
			run: func(t *testing.T, state jobCaseState) {
				t.Helper()
				tickJobUntil(t, state.job, func() bool {
					return state.out.Len() > 0
				}, "timed out waiting for emitted metrics")

				wire := state.out.String()
				assert.Contains(t, wire, "CHART '")
				assert.Contains(t, wire, "BEGIN '")
				assert.Contains(t, wire, "requests")
			},
		},
		"stop cancels in-flight script": {
			setup: func(t *testing.T) jobCaseState {
				t.Helper()
				dir := t.TempDir()
				startedFile := filepath.Join(dir, "started")
				// The script starts a background child that holds the check's output, records its start only then, and
				// waits, so the stop lands while that child runs. The test checks that the stop returns promptly; that
				// the child ends is checked by the ndexec tests.
				scriptPath := filepath.Join(dir, "check_slow.sh")
				script := "#!/bin/sh\nset -eu\nsleep 30 &\necho started > \"$1\"\nwait\n"
				if runtime.GOOS == "windows" {
					// Runs through cmd.exe (script_rewrite_windows.go); each ping waits about 30 s.
					scriptPath = filepath.Join(dir, "check_slow.cmd")
					script = "@echo off\r\nstart /b \"\" ping -n 31 127.0.0.1 >nul\r\necho started> \"%~1\"\r\n" +
						"ping -n 31 127.0.0.1 >nul\r\n"
				}
				writeExecutable(t, scriptPath, script)

				coll := newTestCollector()
				coll.Config.JobConfig = JobConfig{
					Name:          "cancel_job",
					Plugin:        scriptPath,
					Args:          []string{startedFile},
					Timeout:       confDuration(30 * time.Second),
					CheckInterval: confDuration(5 * time.Minute),
					RetryInterval: confDuration(1 * time.Minute),
				}
				coll.Config.UpdateEvery = 1

				out := &lockedBuffer{}
				job := newTestJobV2(t, "cancel_job", coll, out)
				return jobCaseState{job: job, out: out, startedFile: startedFile}
			},
			run: func(t *testing.T, state jobCaseState) {
				t.Helper()
				tickJobUntil(t, state.job, func() bool {
					_, err := os.Stat(state.startedFile)
					return err == nil
				}, "timed out waiting for in-flight script start")
				stopStarted := time.Now()
				state.job.Stop()
				assert.LessOrEqual(t, time.Since(stopStarted), 3*time.Second)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			state := tc.setup(t)

			startDone := make(chan struct{})
			go func() {
				state.job.StartManaged(jobruntime.NewManagedRun(context.Background(), nil))
				close(startDone)
			}()

			waitForJobRunning(t, state.job)

			if name != "stop cancels in-flight script" {
				defer stopAndWaitForJob(t, state.job, startDone)
			}

			tc.run(t, state)

			if name == "stop cancels in-flight script" {
				select {
				case <-startDone:
				case <-time.After(2 * time.Second):
					require.FailNow(t, "timeout waiting for job start loop to exit")
				}
				state.job.Cleanup()
			}
		})
	}
}

func tickJobUntil(t *testing.T, job *jobruntime.JobV2, observed func() bool, failureMessage string) {
	t.Helper()
	timeout := time.NewTimer(2 * time.Second)
	defer timeout.Stop()
	retry := time.NewTicker(10 * time.Millisecond)
	defer retry.Stop()

	for {
		job.Tick(1)
		if observed() {
			return
		}
		select {
		case <-retry.C:
		case <-timeout.C:
			require.FailNow(t, failureMessage)
		}
	}
}

func newTestJobV2(t *testing.T, name string, coll *Collector, out io.Writer) *jobruntime.JobV2 {
	t.Helper()
	job := jobruntime.NewJobV2(jobruntime.JobV2Config{
		PluginName:  "scripts.d",
		Name:        name,
		ModuleName:  "nagios",
		FullName:    "scripts_d_" + name,
		Module:      coll,
		Out:         out,
		UpdateEvery: 1,
	})
	require.NoError(t, job.AutoDetectionManaged(context.Background()))
	return job
}

func waitForJobRunning(t *testing.T, job *jobruntime.JobV2) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !job.IsRunning() {
		time.Sleep(10 * time.Millisecond)
	}
	require.True(t, job.IsRunning(), "job did not enter running state")
}

func stopAndWaitForJob(t *testing.T, job *jobruntime.JobV2, startDone <-chan struct{}) {
	t.Helper()
	job.Stop()
	select {
	case <-startDone:
	case <-time.After(2 * time.Second):
		require.FailNow(t, "timeout waiting for job start loop to exit")
	}
	job.Cleanup()
}

func writeExecutable(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o755), "write executable %s", path)
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Len()
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
