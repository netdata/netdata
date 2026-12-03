// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestProbePrivateFile(t *testing.T) {
	for _, mode := range []string{"read", "write"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			ctx := context.Background()
			const request = 1 << 20 // A single possible offset lets the test verify a full overwrite.
			target := probeTarget{destination: dir, requestSize: request, operation: mode}
			require.NoError(t, target.check(ctx))
			p, err := target.open(ctx, true)
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.close() })

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			for _, entry := range entries {
				assert.False(t, strings.HasPrefix(entry.Name(), "netdata-ioping-"), "probe name remains visible: %s", entry.Name())
			}
			var info unix.Stat_t
			require.NoError(t, unix.Fstat(p.fd, &info))
			assert.Zero(t, info.Mode&0o077)
			assert.EqualValues(t, request, info.Size)
			assert.Positive(t, info.Blocks)

			var before []byte
			if mode == "write" {
				before = readProbeContents(t, p.fd, request)
			}
			elapsed, err := p.measure(ctx)
			require.NoError(t, err)
			assert.Greater(t, elapsed, time.Duration(0))
			if mode == "write" {
				assert.NotEqual(t, before, readProbeContents(t, p.fd, request))
			}

			require.NoError(t, p.close())
			require.NoError(t, p.close())
			_, err = p.measure(ctx)
			require.ErrorIs(t, err, os.ErrClosed)
		})
	}
}

func TestProbeReadsExistingFile(t *testing.T) {
	ctx := context.Background()
	const request = 4096
	data := make([]byte, request)
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	link := filepath.Join(dir, "link")
	require.NoError(t, os.WriteFile(file, data, 0o600))
	require.NoError(t, os.Symlink(file, link))
	target := probeTarget{destination: link, requestSize: request, operation: "read"}
	require.NoError(t, target.check(ctx))

	p, err := target.open(ctx, true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.close() })
	_, err = p.measure(ctx)
	require.NoError(t, err)

	// A successful open cannot authorize publishing a later partial request.
	require.NoError(t, os.Truncate(file, request/2))
	elapsed, err := p.measure(ctx)
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Zero(t, elapsed)
}

func TestProbeRejectsInappropriateTargets(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	link := filepath.Join(dir, "symlink")
	fifo := filepath.Join(dir, "fifo")
	data := []byte("existing data")
	require.NoError(t, os.WriteFile(file, data, 0o600))
	require.NoError(t, os.Symlink(file, link))
	require.NoError(t, unix.Mkfifo(fifo, 0o600))

	for name, tc := range map[string]struct {
		destination string
		size        int
		mode        string
	}{
		"existing file in write mode": {file, len(data), "write"},
		"symlink to existing file":    {link, len(data), "write"},
		"file shorter than request":   {file, len(data) + 1, "read"},
		"named pipe":                  {fifo, len(data), "read"},
		"non-disk character device":   {"/dev/null", len(data), "read"},
		"oversized request":           {dir, (1 << 20) + 1, "read"},
		"unknown mode":                {dir, len(data), "unknown"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			target := probeTarget{destination: tc.destination, requestSize: tc.size, operation: tc.mode}
			require.Error(t, target.check(ctx))
			_, err := target.open(ctx, true)
			require.Error(t, err)
		})
	}
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, data, got)
}

func TestProbeRejectsTargetReplacedDuringOpen(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(file, []byte("original"), 0o600))

	var expected unix.Stat_t
	require.NoError(t, unix.Stat(file, &expected))
	require.NoError(t, os.Rename(file, filepath.Join(dir, "original")))
	require.NoError(t, unix.Mkfifo(file, 0o600))

	_, err := openVerified(file, &expected, unix.O_RDONLY)
	require.ErrorContains(t, err, "destination changed while opening")
}

func TestProbeRejectsReplacedDestination(t *testing.T) {
	for name, tc := range map[string]struct {
		mode      string
		directory bool
		symlink   bool
	}{
		"file":             {mode: "read"},
		"symlink chain":    {mode: "read", symlink: true},
		"directory writes": {mode: "write", directory: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			const request = 4096
			root := t.TempDir()
			current := filepath.Join(root, "current")
			replacement := filepath.Join(root, "replacement")
			destination := current
			switch {
			case tc.directory:
				require.NoError(t, os.Mkdir(current, 0o700))
				require.NoError(t, os.Mkdir(replacement, 0o700))
			case tc.symlink:
				originalFile := filepath.Join(root, "original-file")
				replacementFile := filepath.Join(root, "replacement-file")
				require.NoError(t, os.WriteFile(originalFile, make([]byte, request), 0o600))
				require.NoError(t, os.WriteFile(replacementFile, make([]byte, request), 0o600))
				require.NoError(t, os.Symlink(originalFile, current))
				require.NoError(t, os.Symlink(replacementFile, replacement))
				destination = filepath.Join(root, "destination")
				require.NoError(t, os.Symlink(current, destination))
			default:
				require.NoError(t, os.WriteFile(current, make([]byte, request), 0o600))
				require.NoError(t, os.WriteFile(replacement, make([]byte, request), 0o600))
			}

			target := probeTarget{destination: destination, requestSize: request, operation: tc.mode}
			p, err := target.open(ctx, true)
			require.NoError(t, err)
			t.Cleanup(func() { _ = p.close() })
			_, err = p.measure(ctx)
			require.NoError(t, err)

			require.NoError(t, os.Rename(current, filepath.Join(root, "previous")))
			require.NoError(t, os.Rename(replacement, current))

			elapsed, err := p.measure(ctx)
			require.ErrorContains(t, err, "probe destination changed")
			assert.Zero(t, elapsed)
			require.NoError(t, p.close())

			reopened, err := target.open(ctx, true)
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.close() })
			_, err = reopened.measure(ctx)
			require.NoError(t, err)
		})
	}
}

func TestProbeCancellation(t *testing.T) {
	dir := t.TempDir()
	target := probeTarget{destination: dir, requestSize: 4096, operation: modeRead}
	p, err := target.open(context.Background(), true)
	require.NoError(t, err)
	t.Cleanup(func() { _ = p.close() })

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = target.open(ctx, true)
	require.ErrorIs(t, err, context.Canceled)
	elapsed, err := p.measure(ctx)
	require.ErrorIs(t, err, context.Canceled)
	assert.Zero(t, elapsed)
}

func readProbeContents(t *testing.T, fd, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	n, err := unix.Pread(fd, data, 0)
	require.NoError(t, err)
	require.Equal(t, size, n)
	return data
}
