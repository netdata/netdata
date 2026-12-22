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
	return e.reader.VisitEntryPayloads(func(payload []byte) error {
		name, value, ok := bytes.Cut(payload, []byte("="))
		if !ok {
			return nil
		}
		return visit(name, value)
	})
}

// Scan reads entries of a stream. It sees the files and entries that exist when it starts; flush the writer of the
// stream first to include everything it has accepted. A file that cannot be opened is left out. After an error,
// which includes the end of ctx, the scan stops.
func Scan(ctx context.Context, cfg ScanConfig) iter.Seq2[ScanEntry, error] {
	return func(yield func(ScanEntry, error) bool) {
		if err := scan(ctx, cfg, func(entry ScanEntry) bool { return yield(entry, nil) }); err != nil {
			yield(ScanEntry{}, err)
		}
	}
}

func scan(ctx context.Context, cfg ScanConfig, yield func(ScanEntry) bool) error {
	reader, err := sdkjournal.OpenDirectory(cfg.Dir)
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
	if err := seek(); err != nil {
		return fmt.Errorf("seek in journal stream %s: %w", cfg.Dir, err)
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		ok, err := step()
		if err != nil {
			return fmt.Errorf("read journal stream %s: %w", cfg.Dir, err)
		}
		if !ok {
			return nil
		}
		if cfg.NewestFirst {
			at, err := reader.GetRealtimeUsec()
			if err != nil {
				return fmt.Errorf("read journal stream %s: %w", cfg.Dir, err)
			}
			if at < cfg.FromUsec {
				return nil
			}
		}
		if !yield(ScanEntry{reader: reader}) {
			return nil
		}
	}
}
