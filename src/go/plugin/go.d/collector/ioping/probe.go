// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand/v2"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// operation is the I/O request a probe times.
type operation string

const (
	opRead  operation = modeRead
	opWrite operation = modeWrite
)

// privateFileSize is the size of the file a directory probe creates; requests land at random offsets within it.
const privateFileSize = int64(maxRequestSize)

type destinationKind int

const (
	directoryDestination destinationKind = iota
	fileDestination
	diskDestination
)

// probeSpec describes one operation on the configured destination.
type probeSpec struct {
	destination      string
	requestSize      int
	op               operation
	requireDirectory bool
}

// probeHandle is an open probe: its descriptors, the verified destination identity and the request buffer.
type probeHandle struct {
	destination string
	identity    unix.Stat_t // destination identity, verified before every request
	fd          int         // descriptor the requests use: the private file or the destination itself
	dirFD       int         // directory kept open while its private file exists, otherwise -1
	op          operation
	offsets     int64 // number of request-aligned offsets a request can start at
	buf         []byte
}

// check verifies that the destination accepts the operation. A directory gets a private file that is not filled.
func (s probeSpec) check() error {
	h, err := s.openDestination()
	if err != nil {
		return err
	}
	return h.close()
}

// open returns a handle ready to measure.
func (s probeSpec) open() (*probeHandle, error) {
	h, err := s.openDestination()
	if err != nil {
		return nil, err
	}
	// openDestination configures read caching first, so the fill leaves no cached pages behind:
	// macOS F_NOCACHE does not evict pages that are already resident.
	if h.dirFD >= 0 {
		if err := fillPrivateFile(h.fd); err != nil {
			_ = h.close()
			return nil, err
		}
	}
	if s.op == opWrite {
		h.buf = make([]byte, s.requestSize)
	} else {
		h.buf = makeReadBuffer(s.requestSize)
	}
	return h, nil
}

func (s probeSpec) openDestination() (*probeHandle, error) {
	var info unix.Stat_t
	if err := unix.Stat(s.destination, &info); err != nil {
		return nil, fmt.Errorf("stat probe destination: %w", err)
	}
	kind, err := s.classify(&info)
	if err != nil {
		return nil, err
	}

	h := &probeHandle{
		destination: s.destination,
		op:          s.op,
		fd:          -1,
		dirFD:       -1,
	}
	if kind == directoryDestination {
		if h.dirFD, err = openVerified(s.destination, &info, dirSearchFlag|unix.O_DIRECTORY); err != nil {
			return nil, err
		}
		// Keep the directory open so its identity cannot be reused while the private file exists.
		if h.fd, err = createPrivateFile(h.dirFD, s.destination); err != nil {
			_ = h.close()
			return nil, err
		}
	} else if h.fd, err = openVerified(s.destination, &info, unix.O_RDONLY); err != nil {
		return nil, err
	}
	h.identity = info

	if err := h.setup(kind, int64(s.requestSize), info.Size); err != nil {
		_ = h.close()
		return nil, err
	}
	return h, nil
}

// classify returns the destination kind and rejects one the operation cannot use.
func (s probeSpec) classify(info *unix.Stat_t) (destinationKind, error) {
	mode := uint32(info.Mode & unix.S_IFMT)
	if mode != unix.S_IFDIR && (s.op == opWrite || s.requireDirectory) {
		return 0, errors.New("write and both modes require a directory")
	}
	switch {
	case mode == unix.S_IFDIR:
		return directoryDestination, nil
	case mode == unix.S_IFREG:
		return fileDestination, nil
	case isDiskDevice(mode):
		return diskDestination, nil
	}
	return 0, errors.New("probe destination must be a directory, regular file, or supported disk device")
}

func openVerified(destination string, expected *unix.Stat_t, flags int) (int, error) {
	// Nonblocking open protects against a regular file replaced by a FIFO.
	fd, err := unix.Open(destination, flags|unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_NOCTTY, 0)
	if err != nil {
		return -1, fmt.Errorf("open probe destination: %w", err)
	}
	var actual unix.Stat_t
	if err := unix.Fstat(fd, &actual); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("stat opened probe destination: %w", err)
	}
	if !sameFile(&actual, expected) {
		_ = unix.Close(fd)
		return -1, errors.New("probe destination changed while opening")
	}
	*expected = actual
	return fd, nil
}

func sameFile(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Rdev == b.Rdev && a.Mode&unix.S_IFMT == b.Mode&unix.S_IFMT
}

func createPrivateFile(dirFD int, directory string) (int, error) {
	var token [16]byte
	rand.Read(token[:])
	name := "netdata-ioping-" + hex.EncodeToString(token[:])
	fd, err := unix.Openat(dirFD, name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return -1, fmt.Errorf("create private probe file: %w", err)
	}

	// Remove the name before use. NFS can defer the deletion until close.
	if err := unix.Unlinkat(dirFD, name, 0); err != nil {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("unlink private probe file %q: %w", strings.TrimSuffix(directory, "/")+"/"+name, err)
	}
	return fd, nil
}

// setup sizes the request space and configures read caching.
func (h *probeHandle) setup(kind destinationKind, requestSize, fileSize int64) error {
	size := fileSize
	switch kind {
	case directoryDestination:
		size = privateFileSize
	case diskDestination:
		var blockSize int64
		var err error
		if size, blockSize, err = diskGeometry(h.fd); err != nil {
			return fmt.Errorf("read disk device geometry: %w", err)
		}
		if blockSize < 1 {
			return errors.New("disk device reports an invalid block size")
		}
		if requestSize%blockSize != 0 {
			return fmt.Errorf("request size must be a multiple of the disk device block size (%d bytes)", blockSize)
		}
	}
	if size < requestSize {
		return fmt.Errorf("probe destination is smaller than the %d-byte request", requestSize)
	}
	h.offsets = size / requestSize

	if h.op == opRead {
		if err := configureReadCaching(h.fd, kind == diskDestination); err != nil {
			return fmt.Errorf("configure probe read caching: %w", err)
		}
	}
	return nil
}

func fillPrivateFile(fd int) error {
	// Incompressible data allocates real storage on compressed filesystems.
	data := make([]byte, privateFileSize)
	rand.Read(data)
	if err := pwriteFull(fd, data, 0); err != nil {
		return fmt.Errorf("initialize private probe file: %w", err)
	}
	if err := unix.Fsync(fd); err != nil {
		return fmt.Errorf("sync initial probe file: %w", err)
	}
	return nil
}

// measure times one request at a random request-aligned offset.
func (h *probeHandle) measure() (time.Duration, error) {
	if h.fd < 0 {
		return 0, os.ErrClosed
	}
	if err := h.verifyIdentity(); err != nil {
		return 0, err
	}
	offset := mathrand.Int64N(h.offsets) * int64(len(h.buf))
	if h.op == opWrite {
		return h.measureWrite(offset)
	}
	return h.measureRead(offset)
}

func (h *probeHandle) verifyIdentity() error {
	var current unix.Stat_t
	if err := unix.Stat(h.destination, &current); err != nil {
		return fmt.Errorf("recheck probe destination: %w", err)
	}
	if !sameFile(&current, &h.identity) {
		return errors.New("probe destination changed")
	}
	return nil
}

func (h *probeHandle) measureRead(offset int64) (time.Duration, error) {
	if err := evictCachedRange(h.fd, offset, int64(len(h.buf))); err != nil {
		return 0, fmt.Errorf("prepare probe read: %w", err)
	}
	start := time.Now()
	n, err := unix.Pread(h.fd, h.buf, offset)
	elapsed := time.Since(start)
	if err != nil {
		return 0, fmt.Errorf("read probe destination: %w", err)
	}
	if n != len(h.buf) {
		return 0, fmt.Errorf("read probe destination: %w (%d of %d bytes)", io.ErrUnexpectedEOF, n, len(h.buf))
	}
	return elapsed, nil
}

func (h *probeHandle) measureWrite(offset int64) (time.Duration, error) {
	// Fresh random data keeps compression and deduplication from skipping the write.
	rand.Read(h.buf)
	start := time.Now()
	if err := pwriteFull(h.fd, h.buf, offset); err != nil {
		return 0, fmt.Errorf("write probe file: %w", err)
	}
	err := syncWrite(h.fd)
	elapsed := time.Since(start)
	if err != nil {
		return 0, fmt.Errorf("sync probe file: %w", err)
	}
	return elapsed, nil
}

func pwriteFull(fd int, data []byte, offset int64) error {
	n, err := unix.Pwrite(fd, data, offset)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

// close releases the descriptors. Closing a closed handle does nothing.
func (h *probeHandle) close() error {
	var err error
	if h.fd >= 0 {
		err = unix.Close(h.fd)
		h.fd = -1
	}
	if h.dirFD >= 0 {
		err = errors.Join(err, unix.Close(h.dirFD))
		h.dirFD = -1
	}
	return err
}
