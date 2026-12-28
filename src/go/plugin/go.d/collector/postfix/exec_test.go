// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || freebsd || openbsd || netbsd || dragonfly || darwin

package postfix

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/netdata/netdata/go/plugins/plugin/go.d/pkg/ndexec"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnprivilegedPostqueue_ListQueue(t *testing.T) {
	// nd-run receives the postqueue path and the postqueue arguments.
	useFakeNDRun(t, `printf '%s|' "$@"`)
	postqueue := &unprivilegedPostqueue{
		binPath: "/usr/sbin/postqueue",
		timeout: 5 * time.Second,
	}

	output, err := postqueue.listQueue(t.Context())
	require.NoError(t, err)

	assert.Equal(t, "/usr/sbin/postqueue|-p|", string(output))
}

func TestUnprivilegedPostqueue_ListQueueStopsAtTimeout(t *testing.T) {
	useFakeNDRun(t, `exec sleep 30`)
	postqueue := &unprivilegedPostqueue{
		binPath: "/usr/sbin/postqueue",
		timeout: 100 * time.Millisecond,
	}

	_, err := postqueue.listQueue(t.Context())

	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestUnprivilegedPostqueue_ListQueueStopsWithContext(t *testing.T) {
	started := filepath.Join(t.TempDir(), "started")
	useFakeNDRun(t, `: > '`+started+`'; exec sleep 30`)
	postqueue := &unprivilegedPostqueue{
		binPath: "/usr/sbin/postqueue",
		timeout: 20 * time.Second,
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(started); err == nil {
				cancel()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	_, err := postqueue.listQueue(ctx)

	assert.ErrorIs(t, err, context.Canceled)
}

func useFakeNDRun(t *testing.T, script string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nd-run")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755))
	t.Cleanup(ndexec.SetRunnerPathsForTests(path, ""))
}
