// SPDX-License-Identifier: GPL-3.0-or-later

package ioping

import (
	"errors"
	"math"
	"os"

	"golang.org/x/sys/unix"
)

const dirSearchFlag = unix.O_PATH

func isDiskDevice(mode uint32) bool {
	return mode == unix.S_IFBLK
}

func makeReadBuffer(size int) []byte {
	return make([]byte, size)
}

func diskGeometry(fd int) (size, blockSize int64, err error) {
	bytes, err := unix.IoctlGetUint64(fd, unix.BLKGETSIZE64)
	if err != nil {
		return 0, 0, err
	}
	if bytes > math.MaxInt64 {
		return 0, 0, errors.New("disk device size exceeds the file offset range")
	}
	// Buffered Linux block reads accept byte-granular sizes and offsets.
	return int64(bytes), 1, nil
}

// configureReadCaching disables read-ahead; evictCachedRange drops the requested pages before each read.
func configureReadCaching(fd int, _ bool) error {
	return unix.Fadvise(fd, 0, 0, unix.FADV_RANDOM)
}

func evictCachedRange(fd int, offset, size int64) error {
	start, length := coveringPages(offset, size, int64(os.Getpagesize()))
	return unix.Fadvise(fd, start, length, unix.FADV_DONTNEED)
}

func coveringPages(offset, size, pageSize int64) (start, length int64) {
	// Linux deliberately keeps partially covered pages.
	inPage := offset % pageSize
	return offset - inPage, (inPage + size + pageSize - 1) / pageSize * pageSize
}

func syncWrite(fd int) error {
	return unix.Fdatasync(fd)
}
