// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux && (amd64 || arm64) && cgo && netdata_ebpf_libbpf

package kernelcoverage_test

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/ebpf/internal/process"
)

func TestProcessLifecycle(t *testing.T) {
	if os.Getenv("NETDATA_EBPF_TEST_PROCESS") != "1" {
		t.Skip("requires a quiet, privileged disposable development VM")
	}
	path := os.Getenv("NETDATA_EBPF_TEST_PROCESS_WORKER")
	require.NotEmpty(t, path, "compile testdata/process/workload.c with cc -pthread and supply its path")

	for _, mode := range []struct {
		name         string
		reportErrors bool
	}{
		{name: "lifecycle-only"},
		{name: "with-errors", reportErrors: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			// Start the single-threaded workload before attaching the host-wide reader.
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, path)
			cmd.Stderr = os.Stderr
			input, err := cmd.StdinPipe()
			require.NoError(t, err)
			output, err := cmd.StdoutPipe()
			require.NoError(t, err)
			responses := bufio.NewReader(output)
			require.NoError(t, cmd.Start())
			waited := false
			defer func() {
				if !waited {
					cancel()
					_ = cmd.Wait()
				}
			}()
			ready, err := responses.ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "ready\n", ready)

			reader, err := process.Open(mode.reportErrors)
			require.NoError(t, err)
			defer reader.Close()
			want, initialRunnerThreads := processSnapshot(t, reader)

			sample := func(phase string, waitForRelease bool) (process.Snapshot, int) {
				t.Helper()
				got, runnerThreads := processSnapshot(t, reader)
				if waitForRelease && got.Released < want.Released {
					// sched_process_free can run after waitpid or pthread_join returns.
					t.Logf("%s: waiting for deferred release (%d of %d observed)", phase, got.Released, want.Released)
					deadline := time.Now().Add(5 * time.Second)
					for got.Released < want.Released && time.Now().Before(deadline) {
						time.Sleep(10 * time.Millisecond)
						got, runnerThreads = processSnapshot(t, reader)
					}
				}
				return got, runnerThreads
			}
			step := func(command string, waitForRelease bool) {
				t.Helper()
				_, err := input.Write([]byte(command + "\n"))
				require.NoError(t, err, "%s", command)
				response, err := responses.ReadString('\n')
				require.NoError(t, err, "%s", command)
				require.Equal(t, command+"\n", response)

				got, runnerThreads := sample(command, waitForRelease)
				require.GreaterOrEqual(t, runnerThreads, initialRunnerThreads, "test runner lost a thread")
				started := uint64(runnerThreads - initialRunnerThreads)
				require.GreaterOrEqual(t, got.Threads, started)
				got.Threads -= started
				require.Equal(t, want, got, "%s; host totals require a quiet guest", command)
				t.Logf("%s: %+v (excluding %d new test-runner threads)", command, got, started)
			}

			want.Processes++
			want.Exited++
			want.Released++
			step("plain-fork", true)

			want.Processes++
			step("fork", false)
			step("exec", false)
			want.Exited++
			step("zombie", false)
			want.Released++
			step("reap", true)

			want.Threads++
			step("thread-start", false)
			want.Exited++
			want.Released++
			step("thread-join", true)

			if mode.reportErrors {
				want.Failed += 2 // clone and clone3
				if runtime.GOARCH == "amd64" {
					want.Failed += 2 // native fork and vfork
				}
			}
			step("handler-errors", false)
			step("seccomp-denial", false)

			require.NoError(t, input.Close())
			err = cmd.Wait()
			waited = true
			require.NoError(t, err)
			// Account for the worker's own release before attaching the next reader.
			want.Released++
			got, _ := sample("workload-exit", true)
			require.Equal(t, want.Released, got.Released, "workload-exit; host totals require a quiet guest")
			t.Logf("workload-exit: deferred releases reached %d", got.Released)
		})
	}
}

func processSnapshot(t *testing.T, reader process.Reader) (process.Snapshot, int) {
	t.Helper()
	// Go may start a test-runner thread while the reader is open. Procfs
	// independently identifies those threads without filtering workload starts.
	threads, err := os.ReadDir("/proc/self/task")
	require.NoError(t, err)
	for range 16 {
		value, err := reader.Read()
		require.NoError(t, err)
		now, err := os.ReadDir("/proc/self/task")
		require.NoError(t, err)
		if slices.EqualFunc(threads, now, func(a, b os.DirEntry) bool { return a.Name() == b.Name() }) {
			return value, len(now)
		}
		threads = now
	}
	t.Fatal("test-runner threads changed throughout the snapshot; use a quiet guest")
	return process.Snapshot{}, 0
}
