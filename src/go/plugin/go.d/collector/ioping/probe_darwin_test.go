// SPDX-License-Identifier: GPL-3.0-or-later

package ioping

import (
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// F_NOCACHE does not evict resident pages: a private file filled before read caching is configured would serve
// every read probe from memory.
func TestProbe_ReadPrivateFileStartsUncached(t *testing.T) {
	spec := probeSpec{
		destination: t.TempDir(),
		requestSize: 4096,
		op:          opRead,
	}
	h, err := spec.open()
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.close() })

	data, err := unix.Mmap(h.fd, 0, int(privateFileSize), unix.PROT_READ, unix.MAP_SHARED)
	require.NoError(t, err)
	t.Cleanup(func() { _ = unix.Munmap(data) })
	pages := make([]byte, len(data)/unix.Getpagesize())
	// x/sys has no mincore wrapper on darwin.
	_, _, errno := unix.Syscall(unix.SYS_MINCORE, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)), uintptr(unsafe.Pointer(&pages[0])))
	require.Zero(t, errno)

	var resident int
	for _, flags := range pages {
		resident += int(flags & 1) // MINCORE_INCORE
	}
	assert.Zero(t, resident, "resident pages of the private file")
}
