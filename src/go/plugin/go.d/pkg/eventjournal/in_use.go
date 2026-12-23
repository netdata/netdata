// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
)

const (
	// The journal SDK and journal readers select files by their source prefix and journal suffix, so a file with this
	// prefix and a number at its end does not belong to the stream.
	setAsidePrefix = "deleted-"

	inUseRetryInterval = time.Minute
	inUseWarnAfter     = 10 * time.Minute // longer than a journal query takes
	inUseWarnInterval  = time.Hour
)

// deletionRules describes how the system answers the deletion of a file in use.
type deletionRules struct {
	refusesInUse bool
	remove       func(path string) error
	mayBeInUse   func(error) bool // a refusal for a reason that includes use
	isInUse      func(error) bool // a refusal only because of use
}

// inUseFiles lets retention go on when programs use the files it deletes. Windows refuses to delete a mapped file, and
// journal queries map the files they read, but it allows a rename. A refused file is renamed out of the stream and
// deleted when nothing uses it, so the stream holds the same files as on a system that deletes files in use.
//
// A program can also block the rename. Such a file stays in the stream until a later retention pass can delete it.
type inUseFiles struct {
	deletionRules
	log *logger.Logger

	// Both map a path to the time of its first refusal.
	setAside map[string]time.Time
	kept     map[string]time.Time
	lastKept map[string]time.Time // kept before the last sweep
}

type refusal uint8

const (
	refusalOther    refusal = iota // not a deletion refused because of use
	refusalSetAside                // the file left the stream, so the operation can run again
	refusalKept                    // the file stays in the stream for now
)

func newInUseFiles() *inUseFiles {
	return &inUseFiles{
		deletionRules: systemDeletion,
		log:           logger.New().With("component", "eventjournal"),
		setAside:      make(map[string]time.Time),
		kept:          make(map[string]time.Time),
	}
}

func (f *inUseFiles) pending() bool { return len(f.setAside)+len(f.kept) > 0 }

// refusedDeletion returns the path if err is nothing but a refused deletion of a file that may be in use.
func (f *inUseFiles) refusedDeletion(err error) (string, bool) {
	for err != nil {
		if pathErr, ok := err.(*fs.PathError); ok {
			return pathErr.Path, pathErr.Op == "remove" && f.mayBeInUse(pathErr.Err)
		}
		switch wrapped := err.(type) {
		case interface{ Unwrap() error }:
			err = wrapped.Unwrap()
		case interface{ Unwrap() []error }:
			errs := wrapped.Unwrap()
			if len(errs) != 1 {
				return "", false
			}
			err = errs[0]
		default:
			return "", false
		}
	}
	return "", false
}

// resolve handles the error of an operation that deletes stream files.
func (f *inUseFiles) resolve(err error) refusal {
	path, ok := f.refusedDeletion(err)
	if !ok {
		return refusalOther
	}
	// Free the files of finished readers first, so that only files in use add to the stream's size.
	_ = f.deleteSetAside() // the next sweep reports an error

	now := time.Now()
	name := fmt.Sprintf("%s%s.%d", setAsidePrefix, filepath.Base(path), now.UnixNano())
	target := filepath.Join(filepath.Dir(path), name)
	renameErr := os.Rename(path, target)
	switch {
	case renameErr == nil:
		// A rename needs the same permission as the deletion, so the refusal was about use.
		f.setAside[target] = now
		return refusalSetAside
	case f.isInUse(renameErr):
		if _, ok := f.kept[path]; !ok {
			f.kept[path] = now
			if since, ok := f.lastKept[path]; ok {
				f.kept[path] = since
			}
		}
		return refusalKept
	default:
		return refusalOther
	}
}

// enforce runs a retention pass until no file in use interrupts it. It returns the number of files set aside.
func (f *inUseFiles) enforce(pass func() error) (int, error) {
	for setAside := 0; ; setAside++ {
		err := pass()
		switch f.resolve(err) {
		case refusalSetAside:
		case refusalKept:
			return setAside, nil
		default:
			return setAside, err
		}
	}
}

// removeFile deletes a stream file. It returns false if the file stays in the stream for now.
func (f *inUseFiles) removeFile(path string) (bool, error) {
	err := f.remove(path)
	if err == nil {
		return true, nil
	}
	switch f.resolve(err) {
	case refusalSetAside:
		return true, nil
	case refusalKept:
		return false, nil
	default:
		return false, err
	}
}

// find adds the files that an earlier writer of the stream set aside and could not delete.
func (f *inUseFiles) find(dir string) error {
	machines, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	now := time.Now()
	for _, machine := range machines {
		if !machine.IsDir() {
			continue
		}
		files, err := os.ReadDir(filepath.Join(dir, machine.Name()))
		if err != nil {
			return err
		}
		for _, file := range files {
			if strings.HasPrefix(file.Name(), setAsidePrefix) && file.Type().IsRegular() {
				f.setAside[filepath.Join(dir, machine.Name(), file.Name())] = now
			}
		}
	}
	return nil
}

func (f *inUseFiles) deleteSetAside() error {
	for path := range f.setAside {
		err := f.remove(path)
		switch {
		case err == nil, errors.Is(err, os.ErrNotExist):
			delete(f.setAside, path)
		case !f.mayBeInUse(err):
			return fmt.Errorf("delete journal file set aside: %w", err)
		}
	}
	return nil
}

// sweep starts a new round: it deletes what it can and logs a file that stays in use. The retention pass that follows
// finds the kept files again.
func (f *inUseFiles) sweep(now time.Time) error {
	f.lastKept, f.kept = f.kept, make(map[string]time.Time)
	if err := f.deleteSetAside(); err != nil {
		return err
	}
	var oldest string
	since := now.Add(-inUseWarnAfter)
	for _, files := range []map[string]time.Time{f.setAside, f.lastKept} {
		for path, refused := range files {
			if !refused.After(since) {
				oldest, since = path, refused
			}
		}
	}
	if oldest != "" {
		f.log.Limit("file-in-use", 1, inUseWarnInterval).
			Warningf("cannot delete journal file %s, programs have kept it in use since %s", oldest, since.Format(time.RFC3339))
	}
	return nil
}
