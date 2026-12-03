// SPDX-License-Identifier: GPL-3.0-or-later

//go:build linux || darwin || freebsd

package ioping

import (
	"context"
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

const (
	maxRequestSize   = 1 << 20
	probeWorkingSize = 1 << 20
)

type probe struct {
	fd          int
	targetFD    int
	destination string
	target      unix.Stat_t
	buf         []byte
	slots       int64
	write       bool
}

func openProbe(ctx context.Context, destination string, requestSize int, mode string) (*probe, error) {
	return acquireProbe(ctx, destination, requestSize, mode, true)
}

func checkTarget(ctx context.Context, destination string, requestSize int, mode string) error {
	p, err := acquireProbe(ctx, destination, requestSize, mode, false)
	if err != nil {
		return err
	}
	return p.close()
}

func acquireProbe(ctx context.Context, destination string, requestSize int, mode string, initialize bool) (*probe, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if requestSize < 1 || requestSize > maxRequestSize {
		return nil, fmt.Errorf("request size must be between 1 and %d bytes", maxRequestSize)
	}
	write := mode == "write"
	if !write && mode != "read" {
		return nil, fmt.Errorf("unsupported probe mode %q", mode)
	}

	var info unix.Stat_t
	if err := unix.Stat(destination, &info); err != nil {
		return nil, fmt.Errorf("stat probe destination: %w", err)
	}
	kind := uint32(info.Mode & unix.S_IFMT)
	directory := kind == unix.S_IFDIR
	disk := isDiskDevice(kind)
	if write && !directory {
		return nil, errors.New("write mode requires a directory")
	}
	if !directory && !disk && kind != unix.S_IFREG {
		return nil, errors.New("probe destination must be a directory, regular file, or supported disk device")
	}
	if kind == unix.S_IFREG && info.Size < int64(requestSize) {
		return nil, fmt.Errorf("regular-file destination is smaller than the %d-byte request", requestSize)
	}

	flags := unix.O_RDONLY
	if directory {
		flags = dirSearchFlag | unix.O_DIRECTORY
	}
	fd, err := openVerified(destination, &info, flags)
	if err != nil {
		return nil, err
	}
	targetFD := fd
	if directory {
		// Pin the directory so its identity cannot be reused while the file is open.
		fd, err = createProbeFile(targetFD, destination)
		if err != nil {
			_ = unix.Close(targetFD)
			return nil, err
		}
	}

	p := &probe{
		fd:          fd,
		targetFD:    targetFD,
		destination: destination,
		target:      info,
		write:       write,
	}
	if err := p.prepare(ctx, int64(requestSize), info.Size, directory, disk, initialize); err != nil {
		_ = p.close()
		return nil, err
	}
	if initialize {
		if write {
			p.buf = make([]byte, requestSize)
		} else {
			p.buf = makeReadBuffer(requestSize)
		}
	}
	return p, nil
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
	if !sameTarget(&actual, expected) {
		_ = unix.Close(fd)
		return -1, errors.New("probe destination changed while opening")
	}
	*expected = actual
	return fd, nil
}

func sameTarget(a, b *unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Rdev == b.Rdev && a.Mode&unix.S_IFMT == b.Mode&unix.S_IFMT
}

func createProbeFile(dirFD int, directory string) (int, error) {
	var token [16]byte
	rand.Read(token[:])
	name := "netdata-ioping-" + hex.EncodeToString(token[:])
	flags := unix.O_RDWR | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC
	fd, err := unix.Openat(dirFD, name, flags, 0o600)
	if err != nil {
		return -1, fmt.Errorf("create private probe file: %w", err)
	}

	// Remove the created name before use. NFS can defer deletion until close.
	if err := unix.Unlinkat(dirFD, name, 0); err != nil {
		_ = unix.Close(fd)
		path := strings.TrimSuffix(directory, "/") + "/" + name
		return -1, fmt.Errorf("unlink private probe file %q: %w", path, err)
	}
	return fd, nil
}

func (p *probe) prepare(ctx context.Context, requestSize, size int64, directory, disk, initialize bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	switch {
	case directory:
		size = max(probeWorkingSize, requestSize)
		if initialize {
			if err := initializeProbeFile(p.fd, size); err != nil {
				return err
			}
		}
	case disk:
		var blockSize int64
		var err error
		size, blockSize, err = diskGeometry(p.fd)
		if err != nil {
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
	p.slots = size / requestSize
	if !p.write {
		if err := setupRead(p.fd, disk); err != nil {
			return fmt.Errorf("configure probe read caching: %w", err)
		}
	}
	return ctx.Err()
}

func initializeProbeFile(fd int, size int64) error {
	// Incompressible data allocates actual storage on compressed filesystems.
	data := make([]byte, size)
	rand.Read(data)
	if err := writeProbeAt(fd, data, 0); err != nil {
		return fmt.Errorf("initialize private probe file: %w", err)
	}
	if err := unix.Fsync(fd); err != nil {
		return fmt.Errorf("sync initial probe file: %w", err)
	}
	return nil
}

func (p *probe) measure(ctx context.Context) (time.Duration, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if p.fd < 0 {
		return 0, os.ErrClosed
	}
	var current unix.Stat_t
	if err := unix.Stat(p.destination, &current); err != nil {
		return 0, fmt.Errorf("recheck probe destination: %w", err)
	}
	if !sameTarget(&current, &p.target) {
		return 0, errors.New("probe destination changed")
	}
	size := int64(len(p.buf))
	offset := mathrand.Int64N(p.slots) * size
	if p.write {
		rand.Read(p.buf)
	} else if err := prepareRead(p.fd, offset, size); err != nil {
		return 0, fmt.Errorf("prepare probe read: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var elapsed time.Duration
	var err error
	if p.write {
		elapsed, err = p.measureWrite(offset)
	} else {
		elapsed, err = p.measureRead(offset)
	}
	if err != nil {
		return 0, err
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	return elapsed, nil
}

func (p *probe) measureRead(offset int64) (time.Duration, error) {
	start := time.Now()
	n, err := unix.Pread(p.fd, p.buf, offset)
	elapsed := time.Since(start)
	if err != nil {
		return 0, fmt.Errorf("read probe destination: %w", err)
	}
	if n != len(p.buf) {
		return 0, fmt.Errorf("read probe destination: %w (%d of %d bytes)", io.ErrUnexpectedEOF, n, len(p.buf))
	}
	return elapsed, nil
}

func (p *probe) measureWrite(offset int64) (time.Duration, error) {
	start := time.Now()
	if err := writeProbeAt(p.fd, p.buf, offset); err != nil {
		return 0, fmt.Errorf("write probe file: %w", err)
	}
	err := syncProbeWrite(p.fd)
	elapsed := time.Since(start)
	if err != nil {
		return 0, fmt.Errorf("sync probe file: %w", err)
	}
	return elapsed, nil
}

func writeProbeAt(fd int, data []byte, offset int64) error {
	n, err := unix.Pwrite(fd, data, offset)
	if err != nil {
		return err
	}
	if n != len(data) {
		return io.ErrShortWrite
	}
	return nil
}

func (p *probe) close() error {
	if p.fd < 0 {
		return nil
	}
	fd := p.fd
	p.fd = -1
	err := unix.Close(fd)
	if p.targetFD != fd {
		return errors.Join(err, unix.Close(p.targetFD))
	}
	return err
}
