// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !(darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd || windows)

package filelock

import (
	"io"
	"os"
	"runtime"

	"github.com/gofrs/flock"
	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

func tryLockFile(path string, flags int) (io.Closer, error) {
	// AIX and Solaris use process-associated fcntl locks. Keep the existing
	// backend with its process-local coordination on those Go targets.
	if runtime.GOOS == "aix" || runtime.GOOS == "solaris" {
		flags |= os.O_RDWR
	}
	lock := flock.New(path, flock.SetFlag(flags))
	ok, err := lock.TryLock()
	if !ok {
		_ = lock.Close()
		return nil, err
	}
	info, err := lock.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "lock", Path: path, Err: safefile.ErrNotRegular}
	}
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return lock, nil
}
