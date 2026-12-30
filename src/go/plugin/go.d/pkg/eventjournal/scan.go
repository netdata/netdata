// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"iter"
	"slices"
	"strings"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// ScanConfig selects the entries of a Scan.
type ScanConfig struct {
	// Dir is the directory of a single stream with UniqueOwnerRealtime.
	Dir string
	// Matches select entries by field value: several values of one field are alternatives, and an entry needs a match
	// for every field named. Matches use the index of each file, so the cost follows the entries that match, not the
	// size of the stream. Without matches, every entry is read.
	Matches []FieldMatch
	// FromUsec leaves out entries with an earlier journal time. In a stream with UniqueOwnerRealtime an entry can be
	// written late, but its journal time is never before its source time: a scan from the start of a window reads
	// every entry of that window, and later ones too. Files that end earlier are not opened.
	FromUsec uint64
	// ToUsec leaves out entries with a later journal time. Zero means no limit. Files that start later are not opened.
	// An entry of the window that was written late can have a later journal time, see ScanEntry.JournalUsec.
	ToUsec uint64
	// NewestFirst reverses the order, which is the order in which the entries were written.
	NewestFirst bool
}

// FieldMatch is a field name and the value it must have.
type FieldMatch struct {
	Name, Value string
}

// ScanEntry is an entry of a Scan. It is valid until the scan moves on.
type ScanEntry struct {
	reader      *sdkjournal.Reader
	journalUsec uint64
}

// JournalUsec returns the journal time of the entry, which FromUsec and ToUsec refer to.
func (e ScanEntry) JournalUsec() uint64 { return e.journalUsec }

// Fields calls visit for each field of the entry, in no particular order. The slices are valid during the call only.
func (e ScanEntry) Fields(visit func(name, value []byte) error) error {
	return catchFault(func() error {
		return e.reader.VisitEntryPayloads(func(payload []byte) error {
			name, value, ok := bytes.Cut(payload, []byte("="))
			if !ok {
				return nil
			}
			return visit(name, value)
		})
	})
}

// Scan reads entries in journal time order. Flush first to include all accepted writes. Entries that are written during
// a scan can be missing from it. A scan that fails to open or read a file ends with an error. Damage in a file that ends
// before FromUsec cannot change the result and is not an error.
func Scan(ctx context.Context, cfg ScanConfig) iter.Seq2[ScanEntry, error] {
	return func(yield func(ScanEntry, error) bool) {
		if err := scan(ctx, cfg, func(entry ScanEntry) bool { return yield(entry, nil) }); err != nil {
			yield(ScanEntry{}, err)
		}
	}
}

func scan(ctx context.Context, cfg ScanConfig, yield func(ScanEntry) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	paths, err := scanPaths(cfg.Dir)
	if err != nil {
		return fmt.Errorf("open journal stream %s: %w", cfg.Dir, err)
	}
	// The SDK directory reader skips files on open errors. A stream has
	// disjoint journal times, so we can order its files by their headers
	// and keep just one reader open, even after many rotations.
	type file struct {
		path   string
		header journalHeader
	}
	files := make([]file, 0, len(paths))
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := readJournalHeader(path, chainHeader)
		if err != nil {
			return fmt.Errorf("read journal header %s: %w", path, err)
		}
		// An empty file has no journal time to order it by. An entry that it gets now is written after the scan began.
		if header.empty() {
			continue
		}
		// Opening a file reads the header of each of its entries.
		if !header.endsBefore(cfg.FromUsec) && !cfg.isAfter(header.headRealtime) {
			files = append(files, file{path, header})
		}
	}
	// A rotation between listing and reading the active header can leave
	// a replacement under the original name and an unlisted archive.
	current, err := scanPaths(cfg.Dir)
	if err != nil {
		return err
	}
	if !slices.Equal(paths, current) {
		return fmt.Errorf("journal files changed while opening %s", cfg.Dir)
	}
	slices.SortFunc(files, func(a, b file) int { return cmp.Compare(a.header.headRealtime, b.header.headRealtime) })
	if cfg.NewestFirst {
		slices.Reverse(files)
	}
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		more, err := scanFile(ctx, cfg, file.path, file.header, yield)
		if err != nil {
			return fmt.Errorf("read journal file %s: %w", file.path, err)
		}
		if !more {
			break
		}
	}
	return nil
}

// isAfter reports whether a journal time is later than the scan reads.
func (c ScanConfig) isAfter(usec uint64) bool { return c.ToUsec != 0 && usec > c.ToUsec }

func scanPaths(dir string) ([]string, error) {
	var paths []string
	err := forEachMachineFile(dir, "", func(path string) {
		if strings.HasSuffix(path, journalSuffix) {
			paths = append(paths, path)
		}
	})
	return paths, err
}

func scanFile(ctx context.Context, cfg ScanConfig, path string, listed journalHeader, yield func(ScanEntry) bool) (bool, error) {
	// The SDK maps the files. The faults are caught here and in ScanEntry.Fields, not around the whole scan: yield runs
	// the code of the caller, and an iterator must not recover its panics.
	var reader *sdkjournal.Reader
	err := catchFault(func() (err error) {
		reader, err = sdkjournal.OpenFile(path)
		return err
	})
	if err != nil {
		return false, err
	}
	defer func() { _ = reader.Close() }()

	// The SDK can recover an intact prefix without returning an error.
	// The missing suffix may contain the marker this scan is looking for.
	if reader.RecoveryStatus().Incomplete() {
		return false, fmt.Errorf("incomplete journal tail")
	}
	header := reader.Header()
	if header.SeqnumID() != listed.id || header.HeadEntryRealtime() != listed.headRealtime ||
		header.TailEntrySeqnum() < listed.seqnum {
		return false, fmt.Errorf("journal file changed during scan")
	}

	for _, match := range cfg.Matches {
		reader.AddMatch([]byte(match.Name + "=" + match.Value))
	}
	step, seek := reader.Step, func() error { return reader.SeekRealtimeUsec(cfg.FromUsec) }
	if cfg.NewestFirst {
		step, seek = reader.StepBack, reader.SeekTail
	}
	if err := catchFault(seek); err != nil {
		return false, err
	}
	next := func() (at uint64, ok bool, err error) {
		err = catchFault(func() error {
			ok, err = step()
			if err != nil || !ok {
				return err
			}
			at, err = reader.GetRealtimeUsec()
			return err
		})
		return at, ok, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		at, ok, err := next()
		if err != nil {
			return false, err
		}
		if reader.RecoveryStatus().Incomplete() {
			return false, fmt.Errorf("incomplete journal tail")
		}
		if !ok {
			return true, nil
		}
		// Journal times only increase. A forward scan starts at FromUsec and ends at the first later entry. A backward
		// scan starts at the end of the file, passes the later entries and ends at the first earlier one.
		if cfg.isAfter(at) {
			if cfg.NewestFirst {
				continue
			}
			return false, nil
		}
		if cfg.NewestFirst && at < cfg.FromUsec {
			return true, nil
		}
		if !yield(ScanEntry{
			reader:      reader,
			journalUsec: at,
		}) {
			return false, nil
		}
	}
}
