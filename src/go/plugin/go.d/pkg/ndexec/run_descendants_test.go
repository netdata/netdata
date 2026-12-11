// SPDX-License-Identifier: GPL-3.0-or-later

package ndexec

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// The descendant outlives every bound below, so a run that waits for it or leaves it running is visible.
	runDescendantLifetime = 4 * time.Second
	runDescendantTimeout  = 2 * time.Second
	runReturnBound        = time.Second
)

// runDescendantHelperArgs makes the test binary a fixture command; the role and directory follow "--".
func runDescendantHelperArgs(role, dir string) []string {
	return []string{"-test.run=TestRunDescendantHelper", "--", role, dir}
}

func TestRunDescendantHelper(t *testing.T) {
	sep := slices.Index(os.Args, "--")
	if sep < 0 || len(os.Args) < sep+3 {
		return
	}
	role, dir := os.Args[sep+1], os.Args[sep+2]
	switch role {
	case "descendant":
		if err := os.WriteFile(filepath.Join(dir, "descendant-ready"), nil, 0600); err != nil {
			os.Exit(2)
		}
		time.Sleep(runDescendantLifetime)
		_ = os.WriteFile(filepath.Join(dir, "escaped"), nil, 0600)
		os.Exit(0)
	case "parent-inherit", "parent-null":
		child := exec.Command(os.Args[0], runDescendantHelperArgs("descendant", dir)...)
		if role == "parent-inherit" {
			// The descendant holds the run's output pipes, as a shell's children do.
			child.Stdout, child.Stderr = os.Stdout, os.Stderr
		}
		if err := child.Start(); err != nil {
			os.Exit(3)
		}
		// A broken run cannot leave the fixture alive indefinitely.
		time.Sleep(10 * time.Second)
		os.Exit(0)
	}
}

func TestRunContextEndsDescendants(t *testing.T) {
	self, err := os.Executable()
	require.NoError(t, err)
	opts := RunOptions{
		// Prompt fixture exits under -race.
		Env: append(os.Environ(), "GORACE=atexit_sleep_ms=0"),
	}

	type command struct {
		binPath string
		args    func(dir string) []string
	}
	commands := map[string]command{
		"child shares its output with the descendant": {
			binPath: self,
			args:    func(dir string) []string { return runDescendantHelperArgs("parent-inherit", dir) },
		},
		"descendant has null output": {
			binPath: self,
			args:    func(dir string) []string { return runDescendantHelperArgs("parent-null", dir) },
		},
	}
	if runtime.GOOS == "windows" {
		// The way scripts.d runs a .cmd check: cmd.exe is the child, the script's command the descendant.
		script := filepath.Join(t.TempDir(), "check.cmd")
		body := "@echo off\r\n\"%~1\" -test.run=TestRunDescendantHelper -- descendant \"%~2\"\r\n"
		require.NoError(t, os.WriteFile(script, []byte(body), 0600))
		commands["cmd.exe runs a script that starts the descendant"] = command{
			binPath: windowsCmdPath(),
			args:    func(dir string) []string { return []string{"/c", script, self, dir} },
		}
	}

	for name, cmd := range commands {
		for _, end := range []string{"stop", "timeout"} {
			t.Run(name+"/"+end, func(t *testing.T) {
				t.Parallel()
				dir := t.TempDir()
				ready := filepath.Join(dir, "descendant-ready")

				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				timeout := time.Minute
				wantErr := context.Canceled
				if end == "timeout" {
					timeout = runDescendantTimeout
					wantErr = context.DeadlineExceeded
				}

				started := time.Now()
				args := cmd.args(dir)
				result := make(chan error, 1)
				go func() {
					_, _, _, err := RunDirectWithOptionsUsageContext(ctx, nil, timeout, opts, cmd.binPath, args...)
					result <- err
				}()

				endedAt := started.Add(timeout)
				if end == "stop" {
					require.Eventually(t, func() bool { _, err := os.Stat(ready); return err == nil },
						10*time.Second, 5*time.Millisecond, "descendant did not start")
					endedAt = time.Now()
					cancel()
				}

				var runErr error
				select {
				case runErr = <-result:
				case <-time.After(timeout + runDescendantLifetime + 10*time.Second):
					require.FailNow(t, "run did not return")
				}
				returnedAfter := time.Since(endedAt)
				t.Logf("run returned %v after the %s: %v", returnedAfter.Round(time.Millisecond), end, runErr)

				require.FileExists(t, ready, "descendant did not start before the %s", end)
				assert.ErrorIs(t, runErr, wantErr)
				assert.Less(t, returnedAfter, runReturnBound, "run waited for the descendant")

				// A descendant that survived writes its marker within its lifetime of starting, which preceded the end.
				time.Sleep(runDescendantLifetime + 500*time.Millisecond)
				_, err := os.Stat(filepath.Join(dir, "escaped"))
				assert.True(t, os.IsNotExist(err), "descendant survived the %s", end)
			})
		}
	}
}

func windowsCmdPath() string {
	if path := os.Getenv("ComSpec"); path != "" {
		return path
	}
	return filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
}
