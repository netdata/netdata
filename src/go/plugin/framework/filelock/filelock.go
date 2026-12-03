// SPDX-License-Identifier: GPL-3.0-or-later

package filelock

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

func New(dir string) *Locker {
	return &Locker{
		suffix: ".collector.lock",
		dir:    dir,
		locks:  make(map[string]io.Closer),
	}
}

type Locker struct {
	suffix string
	dir    string
	locks  map[string]io.Closer
}

func (l *Locker) Lock(name string) (bool, error) {
	filename := l.filename(name)

	if _, ok := l.locks[filename]; ok {
		return true, nil
	}

	if err := safefile.CheckRegular(filename); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	flags, err := safefile.NoFollowFlags()
	if err != nil {
		return false, err
	}
	locker, err := tryLockFile(filename, flags|os.O_CREATE)
	if locker == nil {
		return false, err
	}
	l.locks[filename] = locker
	return true, nil
}

// Unlock releases the lock and closes its handle. The lock file remains in place.
func (l *Locker) Unlock(name string) error {
	filename := l.filename(name)

	locker, ok := l.locks[filename]
	if !ok {
		return nil
	}

	err := locker.Close()
	delete(l.locks, filename)
	return err
}

func (l *Locker) UnlockAll() {
	for key, locker := range l.locks {
		_ = locker.Close()
		delete(l.locks, key)
	}
}

func (l *Locker) isLocked(name string) bool {
	_, ok := l.locks[l.filename(name)]
	return ok
}

func (l *Locker) filename(name string) string {
	return filepath.Join(l.dir, name+l.suffix)
}
