// SPDX-License-Identifier: GPL-3.0-or-later

package eventjournal

import (
	"bytes"
	"context"
	"fmt"
	"iter"

	sdkjournal "github.com/netdata/systemd-journal-sdk/go/journal"
)

// ScanConfig selects the entries of a Scan.
type ScanConfig struct {
	// Dir is the directory of one stream.
	Dir string
	// Matches select entries by field value: several values of one field are alternatives, and an entry needs a match
	// for every field named. Matches use the index of each file, so the cost follows the entries that match, not the
	// size of the stream. Without matches, every entry is read.
	Matches []FieldMatch
	// FromUsec leaves out entries with an earlier journal time. In a stream with UniqueOwnerRealtime an entry can be
	// written late, but its journal time is never before its source time: a scan from the start of a window reads
	// every entry of that window, and later ones too.
	FromUsec uint64
	// NewestFirst reverses the order, which is the order in which the entries were written.
	NewestFirst bool
}

// FieldMatch is a field name and the value it must have.
type FieldMatch struct {
	Name, Value string
}

// ScanEntry is an entry of a Scan. It is valid until the scan moves on.
type ScanEntry struct {
	reader *sdkjournal.DirectoryReader
}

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

// Scan reads entries of a stream. It sees the files and entries that exist when it starts; flush the writer of the
// stream first to include everything it has accepted. A file that cannot be opened is left out, and so are the rows of
// a damaged file that the stream has set aside. After an error, which includes the end of ctx and a disk that cannot
// read a file, the scan stops.
func Scan(ctx context.Context, cfg ScanConfig) iter.Seq2[ScanEntry, error] {
	return func(yield func(ScanEntry, error) bool) {
		if err := scan(ctx, cfg, func(entry ScanEntry) bool { return yield(entry, nil) }); err != nil {
			yield(ScanEntry{}, err)
		}
	}
}

func scan(ctx context.Context, cfg ScanConfig, yield func(ScanEntry) bool) error {
	// The SDK maps the files. The faults are caught here and in ScanEntry.Fields, not around the whole scan: yield runs
	// the code of the caller, and an iterator must not recover its panics.
	var reader *sdkjournal.DirectoryReader
	err := catchFault(func() (err error) {
		reader, err = sdkjournal.OpenDirectory(cfg.Dir)
		return err
	})
	if err != nil {
		return fmt.Errorf("open journal stream %s: %w", cfg.Dir, err)
	}
	defer func() { _ = reader.Close() }()

	for _, match := range cfg.Matches {
		reader.AddMatch([]byte(match.Name + "=" + match.Value))
	}
	step, seek := reader.Step, func() error { return reader.SeekRealtimeUsec(cfg.FromUsec) }
	if cfg.NewestFirst {
		step, seek = reader.StepBack, reader.SeekTail
	}
	if err := catchFault(seek); err != nil {
		return fmt.Errorf("seek in journal stream %s: %w", cfg.Dir, err)
	}
	next := func() (ok bool, err error) {
		err = catchFault(func() error {
			ok, err = step()
			if err != nil || !ok || !cfg.NewestFirst {
				return err
			}
			at, err := reader.GetRealtimeUsec()
			ok = at >= cfg.FromUsec
			return err
		})
		return ok, err
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := next()
		if err != nil {
			return fmt.Errorf("read journal stream %s: %w", cfg.Dir, err)
		}
		if !ok {
			return nil
		}
		if !yield(ScanEntry{reader: reader}) {
			return nil
		}
	}
}
