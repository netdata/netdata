// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux || darwin

package java

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	// Stand in for ndsudo without privileges. The parent cannot signal this
	// helper, so the control pipe is the only cancellation mechanism.
	if dir := os.Getenv("JAVA_DISCOVERY_PIPE_TEST"); dir != "" && len(os.Args) == 2 && os.Args[1] == "java-discover-v1" {
		fds := []unix.PollFd{{Fd: 0, Events: unix.POLLIN}}
		if n, err := unix.Poll(fds, 0); n != 0 || err != nil {
			os.Exit(2)
		}
		if os.WriteFile(filepath.Join(dir, "ready"), nil, 0600) != nil {
			os.Exit(3)
		}
		var b [1]byte
		if _, err := os.Stdin.Read(b[:]); err != io.EOF {
			os.Exit(4)
		}
		if os.WriteFile(filepath.Join(dir, "canceled"), nil, 0600) != nil {
			os.Exit(5)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestDiscoveryPipeTracksJobLifetime(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("JAVA_DISCOVERY_PIPE_TEST", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Cleanup(ndexec.DenyNDSudoSignalsForTests())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := (nativeHelper{}).discover(ctx); done <- err }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	require.NoFileExists(t, filepath.Join(dir, "canceled"))
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "canceled"))
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
}
