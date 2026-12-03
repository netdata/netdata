// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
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

func TestProbe_PrivateFile(t *testing.T) {
	for _, op := range []operation{opRead, opWrite} {
		t.Run(string(op), func(t *testing.T) {
			dir := t.TempDir()
			const request = int(maxRequestSize) // A single possible offset lets the test verify a full overwrite.
			spec := probeSpec{
				destination: dir,
				requestSize: request,
				op:          op,
			}
			require.NoError(t, spec.check())
			h, err := spec.open()
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.close() })

			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			for _, entry := range entries {
				assert.False(
					t,
					strings.HasPrefix(entry.Name(), "netdata-ioping-"),
					"probe name remains visible: %s",
					entry.Name(),
				)
			}
			var info unix.Stat_t
			require.NoError(t, unix.Fstat(h.fd, &info))
			assert.Zero(t, info.Mode&0o077)
			assert.EqualValues(t, request, info.Size)
			assert.Positive(t, info.Blocks)

			var before []byte
			if op == opWrite {
				before = readProbeContents(t, h.fd, request)
			}
			elapsed, err := h.measure()
			require.NoError(t, err)
			assert.Greater(t, elapsed, time.Duration(0))
			if op == opWrite {
				assert.NotEqual(t, before, readProbeContents(t, h.fd, request))
			}

			require.NoError(t, h.close())
			require.NoError(t, h.close())
			_, err = h.measure()
			require.ErrorIs(t, err, os.ErrClosed)
		})
	}
}

func TestProbe_ReadsExistingFile(t *testing.T) {
	const request = 4096
	data := make([]byte, request)
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	link := filepath.Join(dir, "link")
	require.NoError(t, os.WriteFile(file, data, 0o600))
	require.NoError(t, os.Symlink(file, link))
	spec := probeSpec{
		destination: link,
		requestSize: request,
		op:          opRead,
	}
	require.NoError(t, spec.check())

	h, err := spec.open()
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.close() })
	_, err = h.measure()
	require.NoError(t, err)

	// A successful open cannot authorize publishing a later partial request.
	require.NoError(t, os.Truncate(file, request/2))
	elapsed, err := h.measure()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	assert.Zero(t, elapsed)
}

func TestProbe_RejectsInappropriateDestinations(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	link := filepath.Join(dir, "symlink")
	fifo := filepath.Join(dir, "fifo")
	data := []byte("existing data")
	require.NoError(t, os.WriteFile(file, data, 0o600))
	require.NoError(t, os.Symlink(file, link))
	require.NoError(t, unix.Mkfifo(fifo, 0o600))

	for name, spec := range map[string]probeSpec{
		"existing file in write mode":    {destination: file, requestSize: len(data), op: opWrite},
		"symlink to existing file":       {destination: link, requestSize: len(data), op: opWrite},
		"existing file in both mode":     {destination: file, requestSize: len(data), op: opRead, requireDirectory: true},
		"file shorter than request":      {destination: file, requestSize: len(data) + 1, op: opRead},
		"named pipe":                     {destination: fifo, requestSize: len(data), op: opRead},
		"non-disk character device":      {destination: "/dev/null", requestSize: len(data), op: opRead},
		"missing destination":            {destination: filepath.Join(dir, "missing"), requestSize: len(data), op: opRead},
		"directory shorter than request": {destination: dir, requestSize: int(maxRequestSize) + 1, op: opRead},
	} {
		t.Run(name, func(t *testing.T) {
			require.Error(t, spec.check())
			_, err := spec.open()
			require.Error(t, err)
		})
	}
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, data, got)
}

func TestProbe_RejectsDestinationReplacedDuringOpen(t *testing.T) {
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

func TestProbe_RejectsReplacedDestination(t *testing.T) {
	for name, tc := range map[string]struct {
		op        operation
		directory bool
		symlink   bool
	}{
		"file":             {op: opRead},
		"symlink chain":    {op: opRead, symlink: true},
		"directory writes": {op: opWrite, directory: true},
	} {
		t.Run(name, func(t *testing.T) {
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

			spec := probeSpec{
				destination: destination,
				requestSize: request,
				op:          tc.op,
			}
			h, err := spec.open()
			require.NoError(t, err)
			t.Cleanup(func() { _ = h.close() })
			_, err = h.measure()
			require.NoError(t, err)

			require.NoError(t, os.Rename(current, filepath.Join(root, "previous")))
			require.NoError(t, os.Rename(replacement, current))

			elapsed, err := h.measure()
			require.ErrorContains(t, err, "probe destination changed")
			assert.Zero(t, elapsed)
			require.NoError(t, h.close())

			reopened, err := spec.open()
			require.NoError(t, err)
			t.Cleanup(func() { _ = reopened.close() })
			_, err = reopened.measure()
			require.NoError(t, err)
		})
	}
}

func readProbeContents(t *testing.T, fd, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	n, err := unix.Pread(fd, data, 0)
	require.NoError(t, err)
	require.Equal(t, size, n)
	return data
}
