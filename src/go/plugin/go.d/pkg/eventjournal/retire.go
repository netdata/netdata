// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// RetireEmptyStream removes a closed owner-retention stream after its last
// journal file is gone. It removes the lease and cursor files and any regular
// files named in ownerFiles, which must be exact leaf names. If any other files
// remain, it leaves the stream in place and returns false. An absent stream is
// already retired.
//
// The caller must prevent all new opens and changes to the stream directory
// until this call returns. The filesystem lease excludes existing writers
// during the check and cleanup. Removing the lease file after unlock depends
// on the caller's exclusion.
func RetireEmptyStream(dir string, ownerFiles ...string) (bool, error) {
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, fmt.Errorf("journal stream %s is not a directory", dir)
	}
	lease, err := lockStream(dir)
	if err != nil {
		return false, err
	}

	empty, err := removeEmptyStreamContents(dir, ownerFiles)
	if unlockErr := lease.Unlock(streamLockName); unlockErr != nil {
		return false, errors.Join(err, fmt.Errorf("release journal stream %s: %w", dir, unlockErr))
	}
	if err != nil || !empty {
		return false, err
	}
	if err := os.Remove(filepath.Join(dir, streamLockFile)); err != nil {
		return false, err
	}
	if err := os.Remove(dir); err != nil {
		return false, err
	}
	return true, nil
}

func removeEmptyStreamContents(dir string, ownerFiles []string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	var dirs, files []string
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(dir, name)
		switch {
		case entry.IsDir():
			machine, err := sdkjournal.ParseUUID(name)
			if err != nil || machine == (sdkjournal.UUID{}) || machine.String() != name {
				return false, nil
			}
			children, err := os.ReadDir(path)
			if err != nil {
				return false, err
			}
			// A clean owner-retention close discards empty active files.
			// Any remaining file may contain retained or set-aside data.
			if len(children) != 0 {
				return false, nil
			}
			dirs = append(dirs, path)
		case !entry.Type().IsRegular():
			return false, nil
		case name == streamLockFile:
			// Keep the lock in place until the other leaves are gone.
		case name == cursorStateName, slices.Contains(ownerFiles, name):
			files = append(files, path)
		default:
			return false, nil
		}
	}
	for _, path := range dirs {
		if err := os.Remove(path); err != nil {
			return false, err
		}
	}
	for _, path := range files {
		if err := os.Remove(path); err != nil {
			return false, err
		}
	}
	return true, nil
}
