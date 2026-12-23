// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/netdata/netdata/go/plugins/logger"
	"github.com/netdata/netdata/go/plugins/pkg/safefile"
)

const (
	// Like setAsidePrefix, this prefix takes a file out of the stream.
	damagedPrefix = "damaged-"

	damagedMaxAge       = 7 * 24 * time.Hour
	damagedWarnInterval = 24 * time.Hour
)

// damagedFiles lets a stream go on in a new file when the content of an old one is damaged. It does not delete a file
// with content right away, because most of its rows can still be readable.
//
// With OwnerRetention the file leaves the stream, whose inventory needs an exact set of files. Its new name is
// damaged-<name>.<number>, where the number is the time of the rename. Only the newest such file is kept, for a limited
// time, so it adds at most one file to the size of the stream.
//
// With MachineRetention the file gets the name that journald and the journal SDK give to such files. Queries still read
// it, and retention counts it and deletes it before the other files.
type damagedFiles struct {
	scope  RetentionScope
	maxAge time.Duration
	log    *logger.Logger
	kept   []damagedFile // with OwnerRetention, oldest first
}

type damagedFile struct {
	path  string
	since time.Time
}

func newDamagedFiles(scope RetentionScope, policy Policy) *damagedFiles {
	f := &damagedFiles{
		scope:  scope,
		maxAge: damagedMaxAge,
		log:    logger.New().With("component", "eventjournal"),
	}
	if policy.MaxDuration > 0 {
		f.maxAge = min(f.maxAge, policy.MaxDuration)
	}
	return f
}

// setAside takes a damaged file out of the way of the stream. The caller has established that its content is damaged:
// a file that cannot be opened or read can be healthy.
func (f *damagedFiles) setAside(path string, damage error) error {
	if f.scope == OwnerRetention {
		// Such a file must not replace one that has rows.
		empty, err := neverWritten(path)
		if err != nil {
			return fmt.Errorf("inspect damaged journal file: %w", err)
		}
		if empty {
			if err := os.Remove(path); err != nil {
				return fmt.Errorf("delete empty journal file: %w", err)
			}
			f.log.Warningf("deleted the journal file %s: its writer stopped before it wrote anything", path)
			return nil
		}
	}
	now := time.Now()
	target, fate := f.target(path, now)
	if err := os.Rename(path, target); err != nil {
		return fmt.Errorf("set aside damaged journal file: %w", err)
	}
	if err := safefile.SyncDir(filepath.Dir(path)); err != nil {
		return fmt.Errorf("sync journal directory %s: %w", filepath.Dir(path), err)
	}
	f.log.Warningf("journal file %s is damaged. The stream goes on without it, and its name is now %s. %s. Damage: %v",
		path, filepath.Base(target), fate, damage)
	if f.scope == OwnerRetention {
		f.kept = append(f.kept, damagedFile{path: target, since: now})
		f.expire(now)
	}
	return nil
}

// neverWritten reports whether a file has no content besides the zeros of its reserved space. A file whose header was
// lost, for example in a power failure, can still have rows.
func neverWritten(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer func() { _ = file.Close() }()
	buf, zeros := make([]byte, 64<<10), make([]byte, 64<<10)
	for {
		n, err := file.Read(buf)
		if !bytes.Equal(buf[:n], zeros[:n]) {
			return false, nil
		}
		if errors.Is(err, io.EOF) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func (f *damagedFiles) target(path string, now time.Time) (target, fate string) {
	if f.scope == MachineRetention {
		stem := strings.TrimSuffix(path, journalSuffix)
		return fmt.Sprintf("%s@%016x-%016x%s~", stem, now.UnixMicro(), os.Getpid(), journalSuffix),
			"Queries still show the rows that can be read"
	}
	name := fmt.Sprintf("%s%s.%d", damagedPrefix, filepath.Base(path), now.UnixNano())
	return filepath.Join(filepath.Dir(path), name),
		fmt.Sprintf("Queries do not show its rows, and it is deleted after %s", f.maxAge)
}

// find adds the files that earlier writers of the stream set aside.
func (f *damagedFiles) find(dir string) error {
	if f.scope != OwnerRetention {
		return nil // The journal SDK's retention finds them.
	}
	err := forEachMachineFile(dir, damagedPrefix, func(path string) {
		number := path[strings.LastIndexByte(path, '.')+1:]
		if nanos, err := strconv.ParseInt(number, 10, 64); err == nil {
			f.kept = append(f.kept, damagedFile{path: path, since: time.Unix(0, nanos)})
		}
	})
	slices.SortFunc(f.kept, func(a, b damagedFile) int { return cmp.Compare(a.since.UnixNano(), b.since.UnixNano()) })
	return err
}

// expire deletes the files that a newer one replaces or that are too old. A file that cannot be deleted does not stop
// the stream. The next sweep tries again.
func (f *damagedFiles) expire(now time.Time) {
	last := len(f.kept) - 1
	kept := f.kept[:0]
	for i, file := range f.kept {
		if i == last && now.Sub(file.since) < f.maxAge {
			kept = append(kept, file)
			continue
		}
		if err := os.Remove(file.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			kept = append(kept, file)
			f.log.Limit("damaged-file-expiry", 1, damagedWarnInterval).
				Warningf("cannot delete the damaged journal file %s: %v", file.path, err)
		}
	}
	f.kept = kept
}
