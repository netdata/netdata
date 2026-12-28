// SPDX-License-Identifier: GPL-3.0-or-later
//go:build linux || darwin

package host

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakehost"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/fakeproc"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/procfs"
	"github.com/netdata/netdata/go/plugins/plugin/java/internal/protocol"
)

// A list reads the markers before a load and ends after it.
func TestListDuringTheEndOfALoad(t *testing.T) {
	f, h := newHost(t)
	enroll(h, checkout, LoadRuntime)
	h.refresh(t.Context())
	next := h.dispatch()
	require.NotNil(t, next)

	// The list waits until somebody writes the name of this thread.
	slow := fakeproc.JVM(fakeproc.PID+1, fakehost.Account, "slow.jar")
	f.Proc.Add(slow)
	thread := procfs.Path(f.Proc.Dir, slow.PID, "task/1/comm")
	require.NoError(t, os.Remove(thread))
	require.NoError(t, syscall.Mkfifo(thread, 0o600))
	listed := make(chan struct{})
	go func() { defer close(listed); h.refresh(context.Background()) }()
	name, err := os.OpenFile(thread, os.O_WRONLY, 0)
	require.NoError(t, err)

	outcome := f.Attach(t.Context(), next.request())
	settled := make(chan struct{})
	go func() { defer close(settled); h.settle(next, outcome, false) }()
	select {
	case <-settled:
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, name.Close())
	<-listed
	<-settled
	require.Equal(t, []string{statusWaitingForData, statusNotMonitored}, statuses(applications(t, h)))
}

func TestMain(m *testing.M) {
	// Stand in for ndsudo without privileges. The parent cannot signal this
	// helper, so the control pipe is the only cancellation mechanism.
	if dir := os.Getenv("JAVA_ATTACH_PIPE_TEST"); dir != "" && len(os.Args) == 2 && os.Args[1] == "java-attach-v2" {
		var req protocol.AttachRequest
		input := json.NewDecoder(os.Stdin)
		if input.Decode(&req) != nil {
			os.Exit(2)
		}
		if req.PID == answeredPID {
			_ = json.NewEncoder(os.Stdout).Encode(protocol.AttachResult{
				Status: protocol.Attached,
				Detail: req.JAR,
			})
			os.Exit(0)
		}
		if os.WriteFile(filepath.Join(dir, "ready"), nil, 0600) != nil {
			os.Exit(3)
		}
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			os.Exit(4)
		}
		if os.WriteFile(filepath.Join(dir, "canceled"), nil, 0600) != nil {
			os.Exit(5)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

const answeredPID = 42

func TestAttachWithHelper(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("JAVA_ATTACH_PIPE_TEST", dir)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Cleanup(ndexec.SetRunnerPathsForTests("", os.Args[0]))
	t.Cleanup(ndexec.DenyNDSudoSignalsForTests())
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.Equal(t, protocol.AttachResult{
		Status: protocol.Attached,
		Detail: fakehost.JAR,
	}, attachWithHelper(ctx, protocol.AttachRequest{
		PID: answeredPID,
		JAR: fakehost.JAR,
	}))

	done := make(chan protocol.AttachResult, 1)
	go func() { done <- attachWithHelper(ctx, protocol.AttachRequest{}) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "ready"))
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
	require.NoFileExists(t, filepath.Join(dir, "canceled"))
	cancel()
	require.Equal(t, protocol.Unknown, (<-done).Status)
	require.Eventually(t, func() bool {
		_, err := os.Stat(filepath.Join(dir, "canceled"))
		return err == nil
	}, 2*time.Second, 10*time.Millisecond)
}
